package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/protocol"
)

type eventLog struct {
	mu     sync.Mutex
	events []upstreamEvent
}

func (l *eventLog) add(event upstreamEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *eventLog) all() []upstreamEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]upstreamEvent(nil), l.events...)
}

// wait allows the handler to finish after the client has seen the result.
func (l *eventLog) wait(t *testing.T) upstreamEvent {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if events := l.all(); len(events) > 0 {
			if len(events) != 1 {
				t.Fatalf("events = %+v, want one", events)
			}
			return events[0]
		}
	}
	t.Fatal("no upstream event")
	return upstreamEvent{}
}

func observedFront(t *testing.T, port int, transport http.RoundTripper) (*httptest.Server, *eventLog) {
	t.Helper()
	handler := NewHandler(routeListFunc(func(context.Context, string) ([]Item, *protocol.Error) {
		return []Item{readyRoute("app.localhost", port)}, nil
	}))
	if transport != nil {
		handler.Transport = transport
	}
	log := &eventLog{}
	handler.observe = log.add
	front := httptest.NewServer(handler)
	t.Cleanup(front.Close)
	return front, log
}

func proxiedStatus(t *testing.T, front *httptest.Server, method string, headers map[string]string) int {
	t.Helper()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("private-body")
	}
	request, err := http.NewRequest(method, front.URL+"/private-path?private=query", body)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = "app.localhost"
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := front.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	return response.StatusCode
}

// rawBackend answers each connection by hand so a test controls how it ends.
func rawBackend(t *testing.T, serve func(net.Conn, *bufio.Reader)) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var connections sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			go func() {
				defer connections.Done()
				defer connection.Close()
				_ = connection.SetDeadline(time.Now().Add(10 * time.Second))
				serve(connection, bufio.NewReader(connection))
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
		connections.Wait()
	})
	return listener.Addr().(*net.TCPAddr).Port
}

func readBackendRequest(reader *bufio.Reader) bool {
	request, err := http.ReadRequest(reader)
	if err != nil {
		return false
	}
	_, err = io.Copy(io.Discard, request.Body)
	return err == nil
}

func closedBackendPort(t *testing.T) int {
	t.Helper()
	closed := httptest.NewServer(http.NotFoundHandler())
	port := targetPort(t, closed)
	closed.Close()
	return port
}

func assertFailure(t *testing.T, event upstreamEvent, category, phase string) {
	t.Helper()
	if event.Category != category || event.Phase != phase {
		t.Fatalf("event = %s at %s, want %s at %s", event.Category, event.Phase, category, phase)
	}
}

func TestUpstreamClassifiesConnectionFailures(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		port := closedBackendPort(t)
		front, log := observedFront(t, port, nil)
		if status := proxiedStatus(t, front, http.MethodGet, nil); status != http.StatusBadGateway {
			t.Fatal(status)
		}
		event := log.wait(t)
		assertFailure(t, event, UpstreamConnectionRefused, UpstreamPhaseDial)
		if event.Port != port || !event.Safe || !strings.HasPrefix(event.Route, "project/") {
			t.Fatalf("event = %+v", event)
		}
	})
	t.Run("dial timeout", func(t *testing.T) {
		transport := loopbackTransport()
		// An expired deadline times out before connecting on every platform; a
		// tiny timeout can lose to a fast refusal where timers are coarse.
		dialer := &net.Dialer{Deadline: time.Now().Add(-time.Second)}
		transport.DialContext = dialer.DialContext
		front, log := observedFront(t, closedBackendPort(t), transport)
		proxiedStatus(t, front, http.MethodGet, nil)
		assertFailure(t, log.wait(t), UpstreamConnectTimeout, UpstreamPhaseDial)
	})
	t.Run("reset", func(t *testing.T) {
		port := rawBackend(t, func(connection net.Conn, reader *bufio.Reader) {
			if readBackendRequest(reader) {
				_ = connection.(*net.TCPConn).SetLinger(0)
			}
		})
		front, log := observedFront(t, port, nil)
		proxiedStatus(t, front, http.MethodPost, nil)
		event := log.wait(t)
		assertFailure(t, event, UpstreamConnectionReset, UpstreamPhaseAwaitHeaders)
		if event.Safe {
			t.Fatal("POST counted as safe")
		}
	})
	t.Run("eof", func(t *testing.T) {
		port := rawBackend(t, func(_ net.Conn, reader *bufio.Reader) { readBackendRequest(reader) })
		front, log := observedFront(t, port, nil)
		proxiedStatus(t, front, http.MethodPost, nil)
		assertFailure(t, log.wait(t), UpstreamUnexpectedEOF, UpstreamPhaseAwaitHeaders)
	})
	for _, reset := range []bool{false, true} {
		name := "reused connection closed"
		if reset {
			name = "reused connection reset"
		}
		t.Run(name, func(t *testing.T) {
			port := rawBackend(t, func(connection net.Conn, reader *bufio.Reader) {
				if !readBackendRequest(reader) {
					return
				}
				_, _ = io.WriteString(connection, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
				if readBackendRequest(reader) && reset {
					_ = connection.(*net.TCPConn).SetLinger(0)
				}
			})
			front, log := observedFront(t, port, nil)
			if status := proxiedStatus(t, front, http.MethodPost, nil); status != http.StatusOK {
				t.Fatal(status)
			}
			if status := proxiedStatus(t, front, http.MethodPost, nil); status != http.StatusBadGateway {
				t.Fatal(status)
			}
			assertFailure(t, log.wait(t), UpstreamReusedConnectionClosed, UpstreamPhaseAwaitHeaders)
		})
	}
}

func TestUpstreamSeparatesBackendStatusFromProxyFailure(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "backend detail", http.StatusBadGateway)
	}))
	defer backend.Close()
	front, log := observedFront(t, targetPort(t, backend), nil)
	if status := proxiedStatus(t, front, http.MethodGet, nil); status != http.StatusBadGateway {
		t.Fatal(status)
	}
	event := log.wait(t)
	if event.Category != UpstreamBackendStatus || event.Status != http.StatusBadGateway || event.Phase != "" {
		t.Fatalf("event = %+v", event)
	}
}

func TestUpstreamClassifiesUpgradeAndClientProtocolFailures(t *testing.T) {
	port := rawBackend(t, func(connection net.Conn, reader *bufio.Reader) {
		if readBackendRequest(reader) {
			_, _ = io.WriteString(connection, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: other\r\n\r\n")
		}
	})
	t.Run("backend switches to another protocol", func(t *testing.T) {
		front, log := observedFront(t, port, nil)
		proxiedStatus(t, front, http.MethodGet, map[string]string{"Connection": "Upgrade", "Upgrade": "websocket"})
		assertFailure(t, log.wait(t), UpstreamUpgradeFailed, UpstreamPhaseUpgrade)
	})
	t.Run("client asks for an invalid protocol", func(t *testing.T) {
		front, log := observedFront(t, port, nil)
		proxiedStatus(t, front, http.MethodGet, map[string]string{"Connection": "Upgrade", "Upgrade": "café"})
		assertFailure(t, log.wait(t), UpstreamClientProtocolError, UpstreamPhaseUpgrade)
	})
}

func TestUpstreamCancellationIsNotAFailure(t *testing.T) {
	t.Run("while awaiting headers", func(t *testing.T) {
		arrived := make(chan struct{})
		backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(arrived)
			<-r.Context().Done()
		}))
		defer backend.Close()
		front, log := observedFront(t, targetPort(t, backend), nil)
		ctx, cancel := context.WithCancel(context.Background())
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, front.URL, nil)
		request.Host = "app.localhost"
		go func() {
			<-arrived
			cancel()
		}()
		if _, err := front.Client().Do(request); err == nil {
			t.Fatal("canceled request succeeded")
		}
		assertFailure(t, log.wait(t), UpstreamClientCanceled, UpstreamPhaseAwaitHeaders)
	})
	t.Run("during the request body", func(t *testing.T) {
		backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
		}))
		defer backend.Close()
		front, log := observedFront(t, targetPort(t, backend), nil)
		connection, err := net.Dial("tcp", front.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(connection, "POST / HTTP/1.1\r\nHost: app.localhost\r\nContent-Length: 100\r\n\r\npartial")
		_ = connection.Close()
		if event := log.wait(t); event.Category != UpstreamClientCanceled {
			t.Fatalf("event = %+v", event)
		}
	})
	t.Run("during the response body", func(t *testing.T) {
		ended := make(chan struct{})
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(ended)
			_, _ = io.WriteString(w, "data: one\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer backend.Close()
		front, log := observedFront(t, targetPort(t, backend), nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, front.URL, nil)
		request.Host = "app.localhost"
		response, err := front.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if _, err := bufio.NewReader(response.Body).ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		cancel()
		<-ended
		front.Close()
		if events := log.all(); len(events) != 0 {
			t.Fatalf("events = %+v", events)
		}
	})
}

func TestUpstreamRecordsAbortedResponseBody(t *testing.T) {
	port := rawBackend(t, func(connection net.Conn, reader *bufio.Reader) {
		if readBackendRequest(reader) {
			_, _ = io.WriteString(connection, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npartial")
		}
	})
	front, log := observedFront(t, port, nil)
	request, _ := http.NewRequest(http.MethodGet, front.URL, nil)
	request.Host = "app.localhost"
	response, err := front.Client().Do(request)
	if err == nil {
		_, err = io.ReadAll(response.Body)
		_ = response.Body.Close()
	}
	if err == nil {
		t.Fatal("truncated response was complete")
	}
	assertFailure(t, log.wait(t), UpstreamResponseAborted, UpstreamPhaseStreamBody)
}
