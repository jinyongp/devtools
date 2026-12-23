package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/ports"
)

// Upstream failure categories. They are decided from error types and errno
// values; error text is never kept, because it carries addresses.
const (
	UpstreamConnectionRefused      = "connection_refused"
	UpstreamConnectionReset        = "connection_reset"
	UpstreamConnectTimeout         = "connect_timeout"
	UpstreamAddressUnavailable     = "address_unavailable"
	UpstreamReusedConnectionClosed = "reused_connection_closed"
	UpstreamUnexpectedEOF          = "unexpected_eof"
	UpstreamResponseAborted        = "response_aborted"
	UpstreamUpgradeFailed          = "upgrade_failed"
	UpstreamClientProtocolError    = "client_protocol_error"
	UpstreamOther                  = "other"

	// These two are counted beside failures but are not proxy failures: the
	// client gave up, or the backend answered with its own 5xx status.
	UpstreamClientCanceled = "client_canceled"
	UpstreamBackendStatus  = "backend_status"

	// The request got through after the proxy waited for the backend to accept
	// a connection. It is not a failure either.
	UpstreamConnectRetried = "connect_retried"
	// The backend refused 127.0.0.1 and accepted ::1. Not a failure.
	UpstreamIPv6OnlyBackend = "ipv6_only_backend"
)

// The loopback address family a request's connection used.
const (
	upstreamIPv4 = "ipv4"
	upstreamIPv6 = "ipv6"
)

// How far a request got toward the backend.
const (
	UpstreamPhaseDial         = "dial"
	UpstreamPhaseWriteRequest = "write_request"
	UpstreamPhaseAwaitHeaders = "await_headers"
	UpstreamPhaseUpgrade      = "upgrade"
	UpstreamPhaseStreamBody   = "stream_body"
)

// upstreamEvent is everything recorded about one request. It has no field for a
// path, query, header, client address, or error text.
type upstreamEvent struct {
	Route    string
	Port     int
	Category string
	Phase    string
	Status   int
	Safe     bool
	Elapsed  time.Duration
	// Attempts counts the dials made for the request, and Waited how long it
	// was held before the last one.
	Attempts int
	Waited   time.Duration
	// Family is empty when no connection was obtained.
	Family string
}

// upstreamAttempt follows one forwarded request through the transport.
type upstreamAttempt struct {
	next   http.RoundTripper
	client context.Context
	stats  *dialStats
	// single dials once instead of waiting for a restarting backend.
	single bool

	mu          sync.Mutex
	attempted   bool
	connected   bool
	reused      bool
	written     bool
	responding  bool
	switched    bool
	family      string
	requestRead error
}

func (a *upstreamAttempt) update(change func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change()
}

func (a *upstreamAttempt) RoundTrip(request *http.Request) (*http.Response, error) {
	stats := &dialStats{client: a.client, single: a.single}
	a.update(func() { a.attempted, a.stats = true, stats })
	trace := &httptrace.ClientTrace{
		// The transport may retry on another connection, so each attempt
		// starts over.
		GetConn: func(string) {
			a.update(func() { a.connected, a.reused, a.written, a.responding, a.family = false, false, false, false, "" })
		},
		GotConn: func(info httptrace.GotConnInfo) {
			family := ""
			if info.Conn != nil {
				if address, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok {
					family = upstreamIPv6
					if address.IP.To4() != nil {
						family = upstreamIPv4
					}
				}
			}
			a.update(func() { a.connected, a.reused, a.family = true, info.Reused, family })
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			a.update(func() { a.written = info.Err == nil })
		},
		GotFirstResponseByte: func() { a.update(func() { a.responding = true }) },
	}
	request = request.WithContext(httptrace.WithClientTrace(context.WithValue(request.Context(), dialStatsKey{}, stats), trace))
	if request.Body != nil && request.Body != http.NoBody {
		request.Body = &observedBody{ReadCloser: request.Body, failed: func(err error) {
			a.update(func() { a.requestRead = err })
		}}
	}
	response, err := a.next.RoundTrip(request)
	if err == nil && response.StatusCode == http.StatusSwitchingProtocols {
		a.update(func() { a.switched = true })
	}
	return response, err
}

// connection reports the address family used, and for a new connection whether
// it needed more than one dial.
func (a *upstreamAttempt) connection() (family string, fresh, retried bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	attempts, _ := a.stats.counts()
	fresh = a.connected && !a.reused
	return a.family, fresh, fresh && attempts > 1
}

// classify names the failure the reverse proxy reported and where it happened.
func (a *upstreamAttempt) classify(err error) (category, phase string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case !a.attempted || a.switched:
		phase = UpstreamPhaseUpgrade
	case !a.connected:
		phase = UpstreamPhaseDial
	case !a.written && !a.responding:
		phase = UpstreamPhaseWriteRequest
	default:
		phase = UpstreamPhaseAwaitHeaders
	}
	var netError net.Error
	timeout := timeoutError(err) || errors.As(err, &netError) && netError.Timeout()
	switch {
	case a.client.Err() != nil || errors.Is(err, context.Canceled):
		category = UpstreamClientCanceled
	case !a.attempted:
		category = UpstreamClientProtocolError
	case a.requestRead != nil:
		// The client's own request body failed, not the backend.
		category = UpstreamClientProtocolError
		if errors.Is(a.requestRead, io.ErrUnexpectedEOF) || errors.As(a.requestRead, &netError) || resetError(a.requestRead) {
			category = UpstreamClientCanceled
		}
	case a.switched:
		category = UpstreamUpgradeFailed
	case timeout && phase == UpstreamPhaseDial:
		category = UpstreamConnectTimeout
	case ports.Refused(err) || unresolved(err):
		category = UpstreamConnectionRefused
	case addressUnavailableError(err):
		category = UpstreamAddressUnavailable
	case a.reused && !a.responding && !timeout:
		// The backend closed an idle connection as it was reused. The error
		// varies with timing: EOF, reset, broken pipe, or a closed socket.
		category = UpstreamReusedConnectionClosed
	case resetError(err):
		category = UpstreamConnectionReset
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		category = UpstreamUnexpectedEOF
	default:
		category = UpstreamOther
	}
	return category, phase
}

// observedBody reports the first read failure before the body is closed.
type observedBody struct {
	io.ReadCloser
	failed func(error)

	mu   sync.Mutex
	done bool
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		b.mu.Lock()
		report := !b.done
		b.done = true
		b.mu.Unlock()
		if report {
			b.failed(err)
		}
	}
	return n, err
}

func (b *observedBody) Close() error {
	// A read that fails because of this close is not a failure of the stream.
	b.mu.Lock()
	b.done = true
	b.mu.Unlock()
	return b.ReadCloser.Close()
}
