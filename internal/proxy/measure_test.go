package proxy

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/protocol"
)

// TestMeasureUpstream measures the real handler behind one HTTP/2 connection
// against controlled loopback backends. It reports numbers and fails only when
// a measurement is invalid. It changes no host setting.
//
//	DEVTOOLS_PROXY_MEASURE=1 go test ./internal/proxy -run '^TestMeasureUpstream$' -count=1 -v -timeout 30m
//
// DEVTOOLS_PROXY_MEASURE_RUNS sets the repetitions (default 20) and
// DEVTOOLS_PROXY_MEASURE_OUTPUT names a file for the JSON result.
func TestMeasureUpstream(t *testing.T) {
	if os.Getenv("DEVTOOLS_PROXY_MEASURE") != "1" {
		t.Skip("set DEVTOOLS_PROXY_MEASURE=1 to measure the upstream path")
	}
	runs := 20
	if raw := os.Getenv("DEVTOOLS_PROXY_MEASURE_RUNS"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 {
			t.Fatalf("DEVTOOLS_PROXY_MEASURE_RUNS = %q, want a positive number", raw)
		}
		runs = value
	}
	report := measureReport{SchemaVersion: 1, Host: measureHost(), Runs: runs}
	report.Cases = append(report.Cases, measureColdBursts(t, runs)...)
	report.Cases = append(report.Cases, measureRestartGaps(t, min(runs, 5))...)
	report.Cases = append(report.Cases, measureIdleBoundaries(t, runs)...)
	report.Cases = append(report.Cases, measureChurn(t, runs)...)

	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if path := os.Getenv("DEVTOOLS_PROXY_MEASURE_OUTPUT"); path != "" {
		if err := os.WriteFile(path, append(encoded, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Printf("proxy-measure: %s\n", encoded)
}

type measureReport struct {
	SchemaVersion int               `json:"schema_version"`
	Host          map[string]string `json:"host"`
	Runs          int               `json:"runs"`
	Cases         []measureCase     `json:"cases"`
}

type measureCase struct {
	Scenario string         `json:"scenario"`
	Params   map[string]any `json:"params"`
	Runs     int            `json:"runs"`
	Requests int            `json:"requests"`
	// Statuses counts responses by status code; "error" is a request the
	// client could not complete.
	Statuses map[string]int `json:"statuses"`
	// Categories counts what the proxy recorded, as category/phase.
	Categories     map[string]int     `json:"categories"`
	RunsWithErrors int                `json:"runs_with_non_200"`
	BackendPeak    int                `json:"backend_peak_connections"`
	BackendOpened  int                `json:"backend_accepted_connections"`
	LatencyMS      map[string]float64 `json:"latency_ms"`

	latencies []time.Duration
}

func newMeasureCase(scenario string, params map[string]any) *measureCase {
	return &measureCase{Scenario: scenario, Params: params, Statuses: map[string]int{}, Categories: map[string]int{}}
}

type measureResult struct {
	status  int
	elapsed time.Duration
}

func (c *measureCase) add(results []measureResult) {
	c.Runs++
	failed := false
	for _, result := range results {
		c.Requests++
		key := "error"
		if result.status != 0 {
			key = strconv.Itoa(result.status)
		}
		failed = failed || result.status != http.StatusOK
		c.Statuses[key]++
		c.latencies = append(c.latencies, result.elapsed)
	}
	if failed {
		c.RunsWithErrors++
	}
}

func (c *measureCase) observe(front *measureFront) {
	front.mu.Lock()
	defer front.mu.Unlock()
	for key, count := range front.categories {
		c.Categories[key] += count
	}
}

func (c *measureCase) backend(backend *measureBackend) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	c.BackendPeak = max(c.BackendPeak, backend.peak)
	c.BackendOpened += backend.accepted
}

func (c *measureCase) finish(t *testing.T) measureCase {
	slices.Sort(c.latencies)
	at := func(percentile float64) float64 {
		if len(c.latencies) == 0 {
			return 0
		}
		rank := int(math.Ceil(percentile*float64(len(c.latencies)))) - 1
		return float64(c.latencies[max(rank, 0)].Microseconds()) / 1000
	}
	c.LatencyMS = map[string]float64{"p50": at(0.5), "p95": at(0.95), "p99": at(0.99), "max": at(1)}
	t.Logf("%s %v: requests=%d statuses=%v categories=%v peak=%d accepted=%d latency_ms=%v",
		c.Scenario, c.Params, c.Requests, c.Statuses, c.Categories, c.BackendPeak, c.BackendOpened, c.LatencyMS)
	return *c
}

func measureHost() map[string]string {
	host := map[string]string{"os": runtime.GOOS, "arch": runtime.GOARCH, "go": runtime.Version(), "cpus": strconv.Itoa(runtime.NumCPU())}
	read := func(name, path string) {
		if value, err := os.ReadFile(path); err == nil {
			host[name] = strings.TrimSpace(string(value))
		}
	}
	switch runtime.GOOS {
	case "linux":
		read("kernel", "/proc/sys/kernel/osrelease")
		read("somaxconn", "/proc/sys/net/core/somaxconn")
		read("tcp_abort_on_overflow", "/proc/sys/net/ipv4/tcp_abort_on_overflow")
		read("ephemeral_port_range", "/proc/sys/net/ipv4/ip_local_port_range")
	case "darwin":
		for name, key := range map[string]string{"kernel": "kern.osrelease", "somaxconn": "kern.ipc.somaxconn", "ephemeral_port_first": "net.inet.ip.portrange.first", "ephemeral_port_last": "net.inet.ip.portrange.last", "msl_ms": "net.inet.tcp.msl"} {
			if value, err := exec.Command("sysctl", "-n", key).Output(); err == nil {
				host[name] = strings.TrimSpace(string(value))
			}
		}
	}
	return host
}

// measureBackend is a development server stand-in on 127.0.0.1.
type measureBackend struct {
	port   int
	server *http.Server
	done   chan struct{}

	mu                   sync.Mutex
	open, peak, accepted int
}

type measureBackendOptions struct {
	backlog int
	// stall holds back the first accept after accepting is allowed to start,
	// as a server whose event loop is busy does.
	stall       <-chan struct{}
	noKeepAlive bool
	idle        time.Duration
	delay       time.Duration
}

type stalledListener struct {
	net.Listener
	stall <-chan struct{}
	once  sync.Once
	stop  chan struct{}
}

func (l *stalledListener) Accept() (net.Conn, error) {
	select {
	case <-l.stall:
	case <-l.stop:
	}
	return l.Listener.Accept()
}

func (l *stalledListener) Close() error {
	l.once.Do(func() { close(l.stop) })
	return l.Listener.Close()
}

func startMeasureBackend(t *testing.T, options measureBackendOptions) *measureBackend {
	t.Helper()
	listener, err := listenMeasureBackend(0)
	if err != nil {
		t.Fatal(err)
	}
	if options.backlog > 0 {
		if err := setBacklog(listener.(*net.TCPListener), options.backlog); err != nil {
			t.Fatal(err)
		}
	}
	return serveMeasureBackend(listener, options)
}

func listenMeasureBackend(port int) (net.Listener, error) {
	return net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
}

func serveMeasureBackend(listener net.Listener, options measureBackendOptions) *measureBackend {
	backend := &measureBackend{port: listener.Addr().(*net.TCPAddr).Port, done: make(chan struct{})}
	backend.server = &http.Server{
		IdleTimeout: options.idle,
		ErrorLog:    log.New(io.Discard, "", 0),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(options.delay)
			_, _ = io.WriteString(w, "ok")
		}),
		ConnState: func(_ net.Conn, state http.ConnState) {
			backend.mu.Lock()
			defer backend.mu.Unlock()
			switch state {
			case http.StateNew:
				backend.accepted++
				backend.open++
				backend.peak = max(backend.peak, backend.open)
			case http.StateClosed, http.StateHijacked:
				backend.open--
			}
		},
	}
	backend.server.SetKeepAlivesEnabled(!options.noKeepAlive)
	if options.stall != nil {
		listener = &stalledListener{Listener: listener, stall: options.stall, stop: make(chan struct{})}
	}
	go func() {
		defer close(backend.done)
		_ = backend.server.Serve(listener)
	}()
	return backend
}

func (b *measureBackend) close() {
	_ = b.server.Close()
	<-b.done
}

// measureFront is the proxy handler behind HTTPS with one client connection.
type measureFront struct {
	server    *httptest.Server
	client    *http.Client
	transport *http.Transport

	mu          sync.Mutex
	connections int
	categories  map[string]int
}

// admission is a measurement-only candidate for a per-backend limit: it counts
// requests until their response headers arrive. The product has no limit.
type admission struct {
	next  http.RoundTripper
	slots chan struct{}
}

func (a admission) RoundTrip(request *http.Request) (*http.Response, error) {
	select {
	case a.slots <- struct{}{}:
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
	defer func() { <-a.slots }()
	return a.next.RoundTrip(request)
}

const measureHostName = "app.localhost"

func startMeasureFront(t *testing.T, port, limit int) *measureFront {
	t.Helper()
	front := &measureFront{categories: map[string]int{}}
	handler := NewHandler(routeListFunc(func(context.Context, string) ([]Item, *protocol.Error) {
		return []Item{readyRoute(measureHostName, port)}, nil
	}))
	front.transport = handler.Transport.(*http.Transport)
	if limit > 0 {
		handler.Transport = admission{next: front.transport, slots: make(chan struct{}, limit)}
	}
	// The warm-up opens the client connection without reaching the backend.
	handler.Guard = func(r *http.Request, _ Item) bool { return r.URL.Path != "/warmup" }
	handler.observe = func(event upstreamEvent) {
		front.mu.Lock()
		defer front.mu.Unlock()
		front.categories[event.Category+"/"+event.Phase]++
	}
	front.server = httptest.NewUnstartedServer(handler)
	front.server.EnableHTTP2 = true
	front.server.Config.ErrorLog = log.New(io.Discard, "", 0)
	front.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			front.mu.Lock()
			defer front.mu.Unlock()
			front.connections++
		}
	}
	front.server.StartTLS()
	front.client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		ForceAttemptHTTP2: true,
		// The test certificate does not name the route host.
		TLSClientConfig: &tls.Config{ServerName: measureHostName, InsecureSkipVerify: true},
	}}
	if result := front.do(http.MethodGet, "/warmup"); result.status == 0 {
		t.Fatal("warm-up request failed")
	}
	return front
}

func (f *measureFront) do(method, path string) measureResult {
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("measured-body")
	}
	request, err := http.NewRequest(method, f.server.URL+path, body)
	if err != nil {
		return measureResult{}
	}
	request.Host = measureHostName
	started := time.Now()
	response, err := f.client.Do(request)
	if err != nil {
		return measureResult{elapsed: time.Since(started)}
	}
	defer response.Body.Close()
	result := measureResult{status: response.StatusCode}
	if _, err := io.Copy(io.Discard, response.Body); err != nil || response.ProtoMajor != 2 {
		result.status = 0
	}
	result.elapsed = time.Since(started)
	return result
}

// burst sends count requests at once. started runs after they are released.
func (f *measureFront) burst(method string, count int, started func()) []measureResult {
	results := make([]measureResult, count)
	release := make(chan struct{})
	var wait sync.WaitGroup
	for i := range results {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-release
			results[i] = f.do(method, "/")
		}()
	}
	close(release)
	if started != nil {
		started()
	}
	wait.Wait()
	return results
}

// close also checks that every request shared one client connection; otherwise
// the numbers do not describe an HTTP/2 page load.
func (f *measureFront) close(t *testing.T) {
	t.Helper()
	f.client.CloseIdleConnections()
	f.server.Close()
	f.transport.CloseIdleConnections()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.connections != 1 {
		t.Errorf("client connections = %d, want 1", f.connections)
	}
}

const measureBurst = 245

func measureColdBursts(t *testing.T, runs int) []measureCase {
	// macOS caps a listen backlog at 128 by default. Asking for it everywhere
	// gives the other systems the same queue without changing their settings.
	const backlog = 128
	var cases []measureCase
	for _, condition := range []struct{ stall, delay time.Duration }{
		{120 * time.Millisecond, 0},
		{500 * time.Millisecond, 0},
		{2 * time.Second, 0},
		// No stall: what a limit costs a backend that serves in parallel.
		{0, 100 * time.Millisecond},
	} {
		for _, keepAlive := range []bool{true, false} {
			for _, limit := range []int{0, 64} {
				result := newMeasureCase("cold_burst", map[string]any{
					"concurrency": measureBurst, "backlog": backlog, "accept_stall_ms": condition.stall.Milliseconds(),
					"handler_delay_ms": condition.delay.Milliseconds(), "backend_keep_alive": keepAlive, "admission_limit": limit,
				})
				for range runs {
					stall := make(chan struct{})
					backend := startMeasureBackend(t, measureBackendOptions{backlog: backlog, stall: stall, noKeepAlive: !keepAlive, delay: condition.delay})
					front := startMeasureFront(t, backend.port, limit)
					result.add(front.burst(http.MethodGet, measureBurst, func() {
						time.AfterFunc(condition.stall, func() { close(stall) })
					}))
					result.observe(front)
					front.close(t)
					backend.close()
					result.backend(backend)
				}
				cases = append(cases, result.finish(t))
			}
		}
	}
	return cases
}

// measureRestartGaps closes a warm backend and serves the same port again after
// a gap, with a burst sent while nothing listens. The 2s retry budget decides
// which gaps are absorbed.
func measureRestartGaps(t *testing.T, runs int) []measureCase {
	var cases []measureCase
	for _, gap := range []time.Duration{50 * time.Millisecond, 300 * time.Millisecond, 1500 * time.Millisecond, 3 * time.Second} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			result := newMeasureCase("restart_gap", map[string]any{"gap_ms": gap.Milliseconds(), "method": method, "concurrency": 60})
			for range runs {
				backend := startMeasureBackend(t, measureBackendOptions{})
				front := startMeasureFront(t, backend.port, 0)
				front.burst(http.MethodGet, 20, nil)
				backend.close()
				result.backend(backend)
				// Let the close reach the pool. A request written while a
				// connection closes is the idle boundary's case, not the gap's.
				time.Sleep(20 * time.Millisecond)
				reopened := make(chan *measureBackend, 1)
				results := front.burst(method, 60, func() {
					time.AfterFunc(gap, func() {
						listener, err := listenMeasureBackend(backend.port)
						if err != nil {
							t.Error(err)
							reopened <- nil
							return
						}
						reopened <- serveMeasureBackend(listener, measureBackendOptions{})
					})
				})
				result.add(results)
				result.observe(front)
				front.close(t)
				if next := <-reopened; next != nil {
					next.close()
					result.backend(next)
				}
			}
			cases = append(cases, result.finish(t))
		}
	}
	return cases
}

// measureIdleBoundaries sends POSTs that arrive as a pooled connection reaches
// an idle timeout. Each lane has its own backend and pool.
func measureIdleBoundaries(t *testing.T, runs int) []measureCase {
	var cases []measureCase
	for _, condition := range []struct {
		backendIdle, gap  time.Duration
		lanes, iterations int
	}{
		// Shorter than the proxy's 1s: the race that remains.
		{40 * time.Millisecond, 40 * time.Millisecond, 4, runs * 5},
		// Equal to the proxy's timeout.
		{time.Second, time.Second, 40, (runs + 1) / 2},
		// The Node default, with requests at the proxy's own boundary.
		{5 * time.Second, time.Second, 40, (runs + 1) / 2},
	} {
		result := newMeasureCase("idle_boundary", map[string]any{
			"backend_idle_ms": condition.backendIdle.Milliseconds(), "request_gap_ms": condition.gap.Milliseconds(),
			"method": http.MethodPost, "lanes": condition.lanes, "iterations": condition.iterations,
		})
		fronts := make([]*measureFront, condition.lanes)
		backends := make([]*measureBackend, condition.lanes)
		for i := range fronts {
			backends[i] = startMeasureBackend(t, measureBackendOptions{idle: condition.backendIdle})
			fronts[i] = startMeasureFront(t, backends[i].port, 0)
		}
		results := make([][]measureResult, condition.lanes)
		var wait sync.WaitGroup
		for lane := range fronts {
			wait.Add(1)
			go func() {
				defer wait.Done()
				for i := range condition.iterations {
					results[lane] = append(results[lane], fronts[lane].burst(http.MethodPost, 2, nil)...)
					// Sweep from 1.5ms before to 1.5ms after the boundary.
					time.Sleep(condition.gap + time.Duration((i+lane)%7-3)*500*time.Microsecond)
				}
			}()
		}
		wait.Wait()
		all := slices.Concat(results...)
		result.add(all)
		for i := range fronts {
			result.observe(fronts[i])
			fronts[i].close(t)
			backends[i].close()
			result.backend(backends[i])
		}
		cases = append(cases, result.finish(t))
	}
	return cases
}

// measureChurn counts the backend connections repeated page loads open.
func measureChurn(t *testing.T, runs int) []measureCase {
	var cases []measureCase
	for _, condition := range []struct {
		pause     time.Duration
		bursts    int
		keepAlive bool
	}{
		{50 * time.Millisecond, runs, true},
		{50 * time.Millisecond, runs, false},
		// Longer than the proxy's idle timeout, so each burst dials again.
		{1200 * time.Millisecond, (runs + 1) / 2, true},
	} {
		result := newMeasureCase("churn", map[string]any{
			"concurrency": 100, "bursts": condition.bursts, "pause_ms": condition.pause.Milliseconds(),
			"backend_keep_alive": condition.keepAlive, "handler_delay_ms": 2,
		})
		backend := startMeasureBackend(t, measureBackendOptions{noKeepAlive: !condition.keepAlive, delay: 2 * time.Millisecond})
		front := startMeasureFront(t, backend.port, 0)
		for range condition.bursts {
			result.add(front.burst(http.MethodGet, 100, nil))
			time.Sleep(condition.pause)
		}
		result.observe(front)
		front.close(t)
		backend.close()
		result.backend(backend)
		cases = append(cases, result.finish(t))
	}
	return cases
}
