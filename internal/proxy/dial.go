package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/ports"
)

// A development server that restarts refuses connections for a moment. No
// request byte has been sent at that point, so dialing again is safe for every
// method. Nothing is sent a second time after a connection is established.
const (
	connectBudget     = 2 * time.Second
	connectFirstDelay = 25 * time.Millisecond
	connectMaxDelay   = 200 * time.Millisecond
)

// heldBodyLimit is the largest HTTP/1 body read before connecting.
const heldBodyLimit = 1 << 20

// holdBody prepares a request for waiting on a restarting backend. An HTTP/1
// server notices that the client left only once the body has been read, and a
// request given up meanwhile must not be delivered. A small body is therefore
// read first; any other HTTP/1 body keeps streaming and gets a single dial.
func holdBody(request *http.Request) (*http.Request, bool) {
	if request.ProtoMajor != 1 || request.Body == nil || request.Body == http.NoBody || request.ContentLength == 0 {
		return request, false
	}
	if request.ContentLength < 0 || request.ContentLength > heldBodyLimit {
		return request, true
	}
	body, err := io.ReadAll(request.Body)
	var rest io.Reader = bytes.NewReader(body)
	if err != nil {
		// Forwarding reports the client's failed body as it did before.
		rest = io.MultiReader(rest, failedReader{err})
	}
	held := request.WithContext(request.Context())
	held.Body = io.NopCloser(rest)
	return held, err != nil
}

type failedReader struct{ err error }

func (r failedReader) Read([]byte) (int, error) { return 0, r.err }

// loopbackDialer connects one backend connection pool. A backend that kept
// refusing for the whole budget is down: until a dial succeeds, each request
// tries it once and fails without waiting.
type loopbackDialer struct {
	dial func(ctx context.Context, network, address string) (net.Conn, error)
	// services dials Compose service names on the project network instead of
	// loopback addresses. A service being replaced has no address for a
	// moment, which counts as refusing.
	services bool

	mu   sync.Mutex
	down map[string]bool
}

func (d *loopbackDialer) refused(err error) bool {
	return ports.Refused(err) || d.services && unresolved(err)
}

func unresolved(err error) bool {
	var lookup *net.DNSError
	return errors.As(err, &lookup)
}

func newLoopbackDialer() *loopbackDialer {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return &loopbackDialer{dial: dialer.DialContext, down: map[string]bool{}}
}

// dialStats follows the dialing done for one request. The transport dials
// apart from the request's context and keeps its values, so the request passes
// its cancellation and receives the counts through them.
type dialStats struct {
	client context.Context
	single bool

	mu          sync.Mutex
	attempts    int
	first, last time.Time
}

type dialStatsKey struct{}

func (s *dialStats) attempt() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = time.Now()
	if s.attempts == 0 {
		s.first = s.last
	}
	s.attempts++
}

// counts returns the dials made and how long the last one had to wait.
func (s *dialStats) counts() (attempts int, waited time.Duration) {
	if s == nil {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts, s.last.Sub(s.first)
}

func (d *loopbackDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("invalid upstream address")
	}
	if ip := net.ParseIP(host); !d.services && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("upstream is not loopback")
	}
	stats, _ := ctx.Value(dialStatsKey{}).(*dialStats)
	if stats == nil {
		stats = &dialStats{client: ctx}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(stats.client, cancel)()

	down := d.isDown(address)
	deadline := time.Now().Add(connectBudget)
	for delay := connectFirstDelay; ; delay = min(2*delay, connectMaxDelay) {
		stats.attempt()
		connection, err := d.attempt(ctx, network, address)
		if err == nil {
			d.setDown(address, false)
			return connection, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !d.refused(err) || stats.single {
			return nil, err
		}
		remaining := time.Until(deadline)
		if down || remaining <= 0 {
			d.setDown(address, true)
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(delay, remaining)):
		}
	}
}

// attempt connects to the IPv4 loopback address, or to the IPv6 one when IPv4
// refuses, as a server bound to "localhost" may listen only there. The IPv4
// error is reported when neither accepts.
func (d *loopbackDialer) attempt(ctx context.Context, network, address string) (net.Conn, error) {
	connection, err := d.attemptAddress(ctx, network, address)
	if err == nil || !ports.Refused(err) || ctx.Err() != nil {
		return connection, err
	}
	host, port, splitErr := net.SplitHostPort(address)
	if splitErr != nil || host != "127.0.0.1" {
		return nil, err
	}
	if connection, fallbackErr := d.attemptAddress(ctx, network, net.JoinHostPort("::1", port)); fallbackErr == nil {
		return connection, nil
	}
	return nil, err
}

// attemptAddress dials once. Where the system takes long to report a refusal,
// an unanswered loopback dial is treated as one.
func (d *loopbackDialer) attemptAddress(ctx context.Context, network, address string) (net.Conn, error) {
	if refusalWait == 0 {
		return d.dial(ctx, network, address)
	}
	limited, cancel := context.WithTimeout(ctx, refusalWait)
	defer cancel()
	connection, err := d.dial(limited, network, address)
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		err = errUnansweredDial(network)
	}
	return connection, err
}

func (d *loopbackDialer) isDown(address string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.down[address]
}

func (d *loopbackDialer) setDown(address string, down bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if down {
		d.down[address] = true
	} else {
		delete(d.down, address)
	}
}
