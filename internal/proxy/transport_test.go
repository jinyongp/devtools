package proxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A backend closes idle connections after its keep-alive timeout, and a POST
// written to one as it closes cannot be retried. The proxy has to give up the
// connection first.
func TestUpstreamDropsIdleConnectionsBeforeTheBackend(t *testing.T) {
	const backendKeepAlive = 1500 * time.Millisecond
	port := rawBackend(t, func(connection net.Conn, reader *bufio.Reader) {
		for idleSince := (time.Time{}); readBackendRequest(reader); idleSince = time.Now() {
			if !idleSince.IsZero() && time.Since(idleSince) >= backendKeepAlive {
				// The request lost the race with the backend's idle close.
				return
			}
			_, _ = io.WriteString(connection, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		}
	})
	front, log := observedFront(t, port, nil)
	for index := range 2 {
		if index > 0 {
			time.Sleep(backendKeepAlive + 100*time.Millisecond)
		}
		if status := proxiedStatus(t, front, http.MethodPost, nil); status != http.StatusOK {
			t.Fatalf("POST %d = %d, events %+v", index, status, log.all())
		}
	}
}

// Concurrent requests to one backend reuse the previous burst's connections.
func TestUpstreamKeepsBurstConnections(t *testing.T) {
	const burst = 32
	var dials atomic.Int64
	var mu sync.Mutex
	waiting, release := 0, make(chan struct{})
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		// Hold every request until the whole burst has its own connection.
		mu.Lock()
		gate := release
		if waiting++; waiting == burst {
			close(release)
			waiting, release = 0, make(chan struct{})
		}
		mu.Unlock()
		select {
		case <-gate:
		case <-time.After(5 * time.Second):
		}
	}))
	backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			dials.Add(1)
		}
	}
	backend.Start()
	defer backend.Close()
	front, _ := observedFront(t, targetPort(t, backend), nil)
	for range 3 {
		var requests sync.WaitGroup
		for range burst {
			requests.Go(func() {
				request, _ := http.NewRequest(http.MethodGet, front.URL, nil)
				request.Host = "app.localhost"
				response, err := front.Client().Do(request)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				if response.StatusCode != http.StatusOK {
					t.Error(response.Status)
				}
			})
		}
		requests.Wait()
	}
	// A dial can still be in flight when a returned connection serves the
	// request that started it, so allow a few beyond one burst.
	if got := dials.Load(); got > burst+burst/4 {
		t.Fatalf("dials = %d for %d requests", got, 3*burst)
	}
}
