package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/expose"
	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/tasks"
)

type snapshotLog struct {
	mu     sync.Mutex
	values []UpstreamSnapshot
	fail   int
}

func (l *snapshotLog) write(snapshot UpstreamSnapshot) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fail > 0 {
		l.fail--
		return errors.New("injected write failure")
	}
	l.values = append(l.values, snapshot)
	return nil
}

func (l *snapshotLog) all() []UpstreamSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]UpstreamSnapshot(nil), l.values...)
}

func (l *snapshotLog) waitEntries(t *testing.T) UpstreamSnapshot {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if values := l.all(); len(values) > 0 && len(values[len(values)-1].Entries) > 0 {
			return values[len(values)-1]
		}
	}
	t.Fatal("entries were not written")
	return UpstreamSnapshot{}
}

func refusedEvent(port int) upstreamEvent {
	return upstreamEvent{Route: "global/route", Port: port, Category: UpstreamConnectionRefused, Phase: UpstreamPhaseDial, Safe: true, Elapsed: time.Millisecond}
}

func TestUpstreamRecorderCompressesBurstsIntoEpisodes(t *testing.T) {
	log := &snapshotLog{}
	recorder := newUpstreamRecorder(log.write, time.Hour)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recorder.now = func() time.Time { return clock }
	recorder.start()
	observe := recorder.observer(UpstreamPoolListener, "listener", "")
	for range 1000 {
		observe(refusedEvent(3000))
	}
	clock = clock.Add(upstreamEpisodeGap)
	observe(refusedEvent(3000))
	clock = clock.Add(upstreamEpisodeGap + time.Millisecond)
	observe(refusedEvent(3000))
	recorder.close()
	observe(refusedEvent(3000))
	recorder.close()
	written := log.all()
	// One write at start and one at close; the burst stays within the interval.
	if len(written) != 2 || len(written[0].Entries) != 0 {
		t.Fatalf("writes = %d", len(written))
	}
	entry := written[1].Entries[0]
	if entry.Count != 1002 || len(entry.Episodes) != 2 || entry.Episodes[0].Count != 1001 || entry.Episodes[1].Count != 1 || !entry.Failure() || entry.LastElapsed != "<10ms" || entry.LastMethod != "safe" {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestUpstreamRecorderThrottlesAndRetriesWrites(t *testing.T) {
	log := &snapshotLog{}
	interval := 50 * time.Millisecond
	recorder := newUpstreamRecorder(log.write, interval)
	recorder.start()
	defer recorder.close()
	observe := recorder.observer(UpstreamPoolLegacy, "", "")
	for end := time.Now().Add(6 * interval); time.Now().Before(end); time.Sleep(time.Millisecond) {
		observe(refusedEvent(3000))
	}
	log.waitEntries(t)
	written := log.all()
	if len(written) < 2 {
		t.Fatalf("writes = %d", len(written))
	}
	for i := 1; i < len(written); i++ {
		// Timestamps are truncated to milliseconds.
		if gap := written[i].WrittenAt.Sub(written[i-1].WrittenAt); gap < interval-time.Millisecond {
			t.Fatalf("writes %d apart = %s", i, gap)
		}
	}
	failing := &snapshotLog{fail: 2}
	retried := newUpstreamRecorder(failing.write, time.Millisecond)
	retried.observer(UpstreamPoolLegacy, "", "")(refusedEvent(3000))
	retried.start()
	defer retried.close()
	failing.waitEntries(t)
}

func TestUpstreamRecorderBoundsKeysEpisodesAndSize(t *testing.T) {
	log := &snapshotLog{}
	recorder := newUpstreamRecorder(log.write, time.Hour)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recorder.now = func() time.Time { return clock }
	recorder.start()
	observe := recorder.observer(UpstreamPoolListener, strings.Repeat("a", 32), "")
	for range upstreamMaxEpisodes + 8 {
		for port := range upstreamMaxKeys + 10 {
			observe(refusedEvent(port + 1))
		}
		clock = clock.Add(time.Minute)
	}
	if len(recorder.entries) != upstreamMaxKeys || len(recorder.entries[UpstreamKey{Pool: UpstreamPoolListener, ListenerID: strings.Repeat("a", 32), Route: "global/route", Port: 1, Category: UpstreamConnectionRefused, Phase: UpstreamPhaseDial}].Episodes) != upstreamMaxEpisodes {
		t.Fatal("memory limits not kept")
	}
	recorder.close()
	written := log.all()
	last := written[len(written)-1]
	body := encodedSize(t, last)
	var listed uint64
	for _, entry := range last.Entries {
		listed += entry.Count
	}
	total := uint64((upstreamMaxEpisodes + 8) * (upstreamMaxKeys + 10))
	if body > upstreamMaxBytes || len(last.Entries) == 0 || listed+last.Dropped != total {
		t.Fatalf("bytes=%d entries=%d listed=%d dropped=%d total=%d", body, len(last.Entries), listed, last.Dropped, total)
	}
}

func encodedSize(t *testing.T, snapshot UpstreamSnapshot) int {
	t.Helper()
	m := Manager{Data: t.TempDir()}
	if err := m.write(upstreamSnapshotFile, snapshot); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(m.path(upstreamSnapshotFile))
	if err != nil {
		t.Fatal(err)
	}
	return int(info.Size())
}

func TestUpstreamDiagnosticsDistinguishesUnavailableFromNoFailures(t *testing.T) {
	m := Manager{Data: t.TempDir()}
	if _, available := m.UpstreamDiagnostics(); available {
		t.Fatal("missing snapshot reported as available")
	}
	recorder := m.upstreamRecorder()
	recorder.start()
	recorder.close()
	snapshot, available := m.UpstreamDiagnostics()
	if !available || len(snapshot.Entries) != 0 || snapshot.StartedAt.IsZero() {
		t.Fatalf("empty snapshot = %+v %t", snapshot, available)
	}
	for name, content := range map[string]string{
		"newer version": `{"schema_version":2,"entries":[]}`,
		"newer field":   `{"schema_version":1,"entries":[],"added":true}`,
		"corrupt":       `{"schema_version":1,`,
	} {
		if err := os.WriteFile(m.path(upstreamSnapshotFile), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if _, available := m.UpstreamDiagnostics(); available {
			t.Fatalf("%s reported as available", name)
		}
	}
}

func privateRequest(t *testing.T, port int, host string) {
	t.Helper()
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/private-path?private-query=1", port), strings.NewReader("private-body"))
	if err != nil {
		t.Fatal(err)
	}
	request.Host = host
	request.Header.Set("Cookie", "private-cookie=1")
	request.Header.Set("X-Private-Header", "private-header")
	response, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadGateway {
		t.Fatal(response.Status)
	}
}

func publishedPools(t *testing.T, m Manager) map[string]UpstreamEntry {
	t.Helper()
	snapshot, available := m.UpstreamDiagnostics()
	if !available {
		t.Fatal("snapshot unavailable after stop")
	}
	body, err := os.ReadFile(m.path(upstreamSnapshotFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private", "127.0.0.1", "dial tcp"} {
		if bytes.Contains(body, []byte(private)) {
			t.Fatalf("snapshot contains %q: %s", private, body)
		}
	}
	pools := map[string]UpstreamEntry{}
	for _, entry := range snapshot.Entries {
		pools[entry.Pool] = entry
	}
	return pools
}

func TestDaemonPublishesListenerAndExposureFailures(t *testing.T) {
	m := liveNetworkManager(t)
	m.ExposureProviders["cloudflared"] = &fakeExposureProvider{}
	ctx := context.Background()
	listener := freeNetworkPort(t)
	if _, e := m.Configure(ctx, "default", fmt.Sprintf("127.0.0.1:%d", listener), "", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if _, e := m.AddGlobal(ctx, "down", closedBackendPort(t), "down.localhost", "", "auto", tasks.ID()); e != nil {
		t.Fatal(e)
	}
	st, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	ref := st.GlobalRoute("down").Ref()
	result, e := m.ExposeStart(ctx, ExposureRequest{Route: ref, Provider: "cloudflared", NoAuth: true, RequestID: tasks.ID()}, project.Context{}, nil, hosts.Manager{Data: m.Data, Isolated: true})
	if e != nil {
		t.Fatal(e)
	}
	share := result.(map[string]any)["item"].(expose.Public)
	privateRequest(t, listener, "down.localhost")
	privateRequest(t, share.OriginPort, "public.example")
	if _, e := m.stop(ctx); e != nil {
		t.Fatal(e)
	}
	pools := publishedPools(t, m)
	direct, shared := pools[UpstreamPoolListener], pools[UpstreamPoolExposure]
	if direct.Category != UpstreamConnectionRefused || direct.Route != ref.Key() || direct.ListenerID == "" || direct.LastMethod != "unsafe" {
		t.Fatalf("listener entry = %+v", direct)
	}
	if shared.Category != UpstreamConnectionRefused || shared.ExposureID != share.ID || shared.ListenerID != direct.ListenerID {
		t.Fatalf("exposure entry = %+v", shared)
	}
}

func TestLegacyDaemonPublishesFailures(t *testing.T) {
	var port int
	m := testManager(t)
	m.Listen = func(int) ([]net.Listener, error) {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		port = listener.Addr().(*net.TCPAddr).Port
		return []net.Listener{listener}, nil
	}
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	m.Spawn = func(_ string, id string) error {
		go func() { defer close(done); _ = m.Serve(ctx, id) }()
		return nil
	}
	defer func() {
		cancel()
		<-done
	}()
	networkRoute(t, m, "down.localhost", "default", closedBackendPort(t))
	reserved := testPort()
	if _, e := m.Apply(ctx, Request{Action: "start", Port: &reserved, RequestID: tasks.ID()}); e != nil {
		t.Fatal(e)
	}
	privateRequest(t, port, "down.localhost")
	if _, e := m.stop(ctx); e != nil {
		t.Fatal(e)
	}
	entry := publishedPools(t, m)[UpstreamPoolLegacy]
	if entry.Category != UpstreamConnectionRefused || entry.Count != 1 {
		t.Fatalf("legacy entry = %+v", entry)
	}
}
