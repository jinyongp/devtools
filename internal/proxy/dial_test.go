package proxy

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// restartBackend serves port again after the gap, as a development server does
// while it restarts. It counts the requests that arrive.
func restartBackend(t *testing.T, port int, gap time.Duration) *atomic.Int64 {
	t.Helper()
	requests := &atomic.Int64{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.Copy(w, r.Body)
	})}
	done := make(chan struct{})
	timer := time.AfterFunc(gap, func() {
		defer close(done)
		listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			t.Error(err)
			return
		}
		_ = server.Serve(listener)
	})
	t.Cleanup(func() {
		if !timer.Stop() {
			_ = server.Close()
			<-done
		}
	})
	return requests
}

func TestUpstreamWaitsForRestartingBackend(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			port := closedBackendPort(t)
			front, log := observedFront(t, port, nil)
			requests := restartBackend(t, port, 300*time.Millisecond)
			if status := proxiedStatus(t, front, method, nil); status != http.StatusOK {
				t.Fatal(status)
			}
			event := log.wait(t)
			assertFailure(t, event, UpstreamConnectRetried, UpstreamPhaseDial)
			if event.Attempts < 2 || event.Waited < 200*time.Millisecond || (UpstreamEntry{UpstreamKey: UpstreamKey{Category: event.Category}}).Failure() {
				t.Fatalf("event = %+v", event)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("backend received %d requests", got)
			}
		})
	}
}

func timedStatus(t *testing.T, front *httptest.Server, method string) (int, time.Duration) {
	t.Helper()
	started := time.Now()
	status := proxiedStatus(t, front, method, nil)
	return status, time.Since(started)
}

func TestUpstreamFailsFastWhileBackendIsDown(t *testing.T) {
	port := closedBackendPort(t)
	front, log := observedFront(t, port, nil)
	status, elapsed := timedStatus(t, front, http.MethodGet)
	if status != http.StatusBadGateway || elapsed < connectBudget {
		t.Fatalf("first request = %d after %s", status, elapsed)
	}
	for range 3 {
		// One attempt each; where a refusal is slow to arrive it is bounded.
		if status, elapsed := timedStatus(t, front, http.MethodPost); status != http.StatusBadGateway || elapsed > time.Second {
			t.Fatalf("request while down = %d after %s", status, elapsed)
		}
	}
	events := log.all()
	if len(events) != 4 || events[0].Attempts < 3 || events[0].Waited < connectBudget/2 || events[3].Attempts != 1 || events[3].Category != UpstreamConnectionRefused {
		t.Fatalf("events = %+v", events)
	}

	// Another backend of the same pool is not affected.
	other := closedBackendPort(t)
	ready := restartBackend(t, other, 100*time.Millisecond)
	transport := loopbackTransport()
	defer transport.CloseIdleConnections()
	for _, target := range []int{port, other} {
		shared, _ := observedFront(t, target, transport)
		want := http.StatusOK
		if target == port {
			want = http.StatusBadGateway
		}
		if status := proxiedStatus(t, shared, http.MethodGet, nil); status != want {
			t.Fatalf("port %d = %d, want %d", target, status, want)
		}
	}
	if ready.Load() != 1 {
		t.Fatal(ready.Load())
	}

	// The first request after the backend returns succeeds and clears the mark,
	// so the next restart is waited for again.
	restartBackend(t, port, 0)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if status := proxiedStatus(t, front, http.MethodGet, nil); status == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("backend stayed down")
		}
	}
}

func TestDialerForgetsDownBackendAfterSuccess(t *testing.T) {
	port := closedBackendPort(t)
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	dialer := newLoopbackDialer()
	if _, err := dialer.DialContext(context.Background(), "tcp", address); err == nil {
		t.Fatal("closed port accepted")
	}
	if !dialer.isDown(address) || newLoopbackDialer().isDown(address) {
		t.Fatal("down state is not kept per pool")
	}
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	connection, err := dialer.DialContext(context.Background(), "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	if dialer.isDown(address) {
		t.Fatal("still down after a successful dial")
	}
}

// The transport dials apart from the request's context, so cancellation has to
// reach the retry loop another way.
func TestUpstreamStopsDialingWhenTheClientLeaves(t *testing.T) {
	port := closedBackendPort(t)
	dialer := newLoopbackDialer()
	var dials atomic.Int64
	direct := dialer.dial
	dialer.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		return direct(ctx, network, address)
	}
	transport := loopbackTransport()
	transport.DialContext = dialer.DialContext
	front, log := observedFront(t, port, transport)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	// Without a body: an HTTP/1 server notices a departed client only after
	// the request body has been read.
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, front.URL, nil)
	request.Host = "app.localhost"
	if _, err := front.Client().Do(request); err == nil {
		t.Fatal("canceled request succeeded")
	}
	event := log.wait(t)
	assertFailure(t, event, UpstreamClientCanceled, UpstreamPhaseDial)
	time.Sleep(100 * time.Millisecond)
	stopped := dials.Load()
	time.Sleep(500 * time.Millisecond)
	if got := dials.Load(); got != stopped {
		t.Fatalf("dialing continued: %d then %d", stopped, got)
	}
	if dialer.isDown(net.JoinHostPort("127.0.0.1", strconv.Itoa(port))) {
		t.Fatal("an abandoned dial marked the backend down")
	}
}

// ipv6Backend listens on ::1 only, after the gap. It answers with the Host it
// received.
// A request the client gave up while its backend restarts must not reach the
// backend afterwards, or the client's own retry runs the operation twice.
func TestUpstreamDoesNotDeliverAnAbandonedBody(t *testing.T) {
	for name, body := range map[string]func() io.Reader{
		"small":  func() io.Reader { return strings.NewReader("buy") },
		"large":  func() io.Reader { return bytes.NewReader(make([]byte, heldBodyLimit+1)) },
		"stream": func() io.Reader { return io.MultiReader(strings.NewReader("buy")) },
	} {
		t.Run(name, func(t *testing.T) {
			port := closedBackendPort(t)
			front, log := observedFront(t, port, loopbackTransport())
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			received := restartBackend(t, port, 900*time.Millisecond)
			request, _ := http.NewRequestWithContext(ctx, http.MethodPost, front.URL, body())
			request.Host = "app.localhost"
			if response, err := front.Client().Do(request); err == nil {
				_ = response.Body.Close()
			}
			log.wait(t)
			time.Sleep(1500 * time.Millisecond)
			if got := received.Load(); got != 0 {
				t.Fatalf("backend received %d abandoned requests", got)
			}
		})
	}
}

func ipv6Backend(t *testing.T, port int, gap time.Duration) int {
	t.Helper()
	listen := func() (net.Listener, error) {
		return net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
	}
	listener, err := listen()
	if err != nil {
		t.Skip("no IPv6 loopback:", err)
	}
	port = listener.Addr().(*net.TCPAddr).Port
	if gap > 0 {
		_ = listener.Close()
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, r.Host)
	})}
	done := make(chan struct{})
	timer := time.AfterFunc(gap, func() {
		defer close(done)
		if gap > 0 {
			if listener, err = listen(); err != nil {
				t.Error(err)
				return
			}
		}
		_ = server.Serve(listener)
	})
	t.Cleanup(func() {
		if !timer.Stop() {
			_ = server.Close()
			<-done
		}
	})
	return port
}

func TestUpstreamReachesIPv6OnlyBackend(t *testing.T) {
	for name, gap := range map[string]time.Duration{"listening": 0, "restarting": 300 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			port := ipv6Backend(t, 0, gap)
			transport := loopbackTransport()
			defer transport.CloseIdleConnections()
			front, log := observedFront(t, port, transport)
			request, _ := http.NewRequest(http.MethodPost, front.URL, strings.NewReader("body"))
			request.Host = "app.localhost"
			response, err := front.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK || string(body) != "127.0.0.1:"+strconv.Itoa(port) {
				t.Fatal(response.Status, string(body))
			}
			// A reused connection is not counted again.
			if status := proxiedStatus(t, front, http.MethodGet, nil); status != http.StatusOK {
				t.Fatal(status)
			}
			var found []string
			for _, event := range log.all() {
				if event.Family != upstreamIPv6 || (UpstreamEntry{UpstreamKey: UpstreamKey{Category: event.Category}}).Failure() {
					t.Fatalf("event = %+v", event)
				}
				found = append(found, event.Category)
			}
			want := []string{UpstreamIPv6OnlyBackend}
			if gap > 0 {
				want = []string{UpstreamConnectRetried, UpstreamIPv6OnlyBackend}
			}
			if !slices.Equal(found, want) {
				t.Fatalf("events = %v, want %v", found, want)
			}
		})
	}
}

func TestUpstreamPrefersIPv4(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer backend.Close()
	port := targetPort(t, backend)
	ipv6Backend(t, port, 0)
	front, log := observedFront(t, port, nil)
	if status := proxiedStatus(t, front, http.MethodGet, nil); status != http.StatusAccepted || len(log.all()) != 0 {
		t.Fatal(status, log.all())
	}
}

func TestUpstreamUpgradesAfterRestart(t *testing.T) {
	port := closedBackendPort(t)
	front, log := observedFront(t, port, nil)
	listening := make(chan net.Listener, 1)
	served := make(chan struct{})
	time.AfterFunc(200*time.Millisecond, func() {
		defer close(served)
		listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		listening <- listener
		if err != nil {
			t.Error(err)
			return
		}
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		buffer := make([]byte, 4096)
		_, _ = connection.Read(buffer)
		_, _ = io.WriteString(connection, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	})
	status := proxiedStatus(t, front, http.MethodGet, map[string]string{"Connection": "Upgrade", "Upgrade": "websocket"})
	if listener := <-listening; listener != nil {
		_ = listener.Close()
	}
	<-served
	if status != http.StatusSwitchingProtocols {
		t.Fatal(status)
	}
	assertFailure(t, log.wait(t), UpstreamConnectRetried, UpstreamPhaseDial)
}
