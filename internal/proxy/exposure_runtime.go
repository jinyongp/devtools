package proxy

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jinyongp/devtools/internal/expose"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/protocol"
)

type publicIngress struct {
	Authority, Scheme string
	Authenticated     bool
}
type ingressKey struct{}
type exposureRuntime struct {
	mu        sync.Mutex
	stopMu    sync.Mutex
	record    expose.Record
	auth      string
	sessions  expose.Sessions
	transport *http.Transport
	bridge    *http.Server
	provider  expose.ProviderSession
	owner     *networkRuntime
	observe   func(upstreamEvent)
	probing   atomic.Bool
}

func validateLANListener(l network.Listener, httpPort, httpsPort int) *protocol.Error {
	host := l.HTTPHost
	if httpsPort > 0 {
		host = l.HTTPSHost
	} else if httpPort == 0 {
		return expose.Failure("lan_listener_required")
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() {
		return expose.Failure("lan_listener_required")
	}
	return nil
}

func (r *networkRuntime) exposure(ctx context.Context, q exposureRPCRequest) (expose.Public, *protocol.Error) {
	r.exposureMu.Lock()
	defer r.exposureMu.Unlock()
	store := expose.Store{Data: r.manager.Data}
	record, e := store.ReadContext(ctx, q.ID)
	if e != nil {
		return expose.Public{}, e
	}
	if record.Generation != q.Generation {
		return expose.Public{}, expose.Failure("request_conflict")
	}
	current := r.exposures[q.ID]
	if q.Action == "status" {
		if current != nil {
			current.mu.Lock()
			defer current.mu.Unlock()
			return current.record.Public, nil
		}
		if record.State == "active" || record.State == "starting" {
			record.State = "recovery_required"
			record.Reason = "daemon_restarted"
			if record.Auth {
				record.State = "auth_required"
				record.Reason = "authentication_lost"
			}
		}
		return record.Public, nil
	}
	if q.Action == "stop" {
		if current != nil {
			return current.stop("stop_requested")
		}
		return r.manager.stopDetachedExposure(r.ctx, record)
	}
	if q.Action != "start" {
		return expose.Public{}, expose.Failure("invalid_argument")
	}
	if current != nil {
		current.mu.Lock()
		defer current.mu.Unlock()
		return current.record.Public, nil
	}
	if record.State == "stopped" || record.State == "auth_required" {
		return record.Public, expose.Failure("auth_required")
	}
	if record.Auth {
		if e := expose.ValidateAuth(q.Auth, false); e != nil {
			return record.Public, e
		}
	} else if q.Auth != "" {
		return record.Public, expose.Failure("request_conflict")
	}
	startingRecord := record
	startingRecord.State = "starting"
	x := &exposureRuntime{record: startingRecord, auth: q.Auth, owner: r, transport: loopbackTransport(), observe: r.upstream.observer(UpstreamPoolExposure, record.Pin.ListenerID, record.ID)}
	started := false
	defer func() {
		if !started {
			x.transport.CloseIdleConnections()
		}
	}()
	// Nothing is reachable yet. The recorded reason lets the starting command
	// remove the exposure instead of leaving its route pinned.
	refuse := func(e *protocol.Error) (expose.Public, *protocol.Error) {
		record.State, record.Reason = "recovery_required", e.Code
		_ = store.Write(record)
		return record.Public, e
	}
	if !x.valid() {
		return refuse(expose.Failure("exposure_identity_changed"))
	}
	if record.Provider == "lan" {
		for _, other := range r.exposures {
			other.mu.Lock()
			conflict := other.record.State == "active" && other.record.Host == record.Host && other.record.Listener == record.Listener
			other.mu.Unlock()
			if conflict {
				return refuse(expose.Failure("host_conflict"))
			}
		}
	} else {
		provider := r.manager.ExposureProviders[record.Provider]
		if provider == nil && record.Provider == "cloudflared" {
			provider = expose.Cloudflared{Data: r.manager.Data}
		}
		if provider == nil && record.Provider == "tailscale" {
			provider = expose.Tailscale{Data: r.manager.Data}
		}
		if provider == nil {
			return refuse(expose.Failure("provider_not_installed"))
		}
		socket, e := r.bindOrigin(&record)
		if e != nil {
			return refuse(e)
		}
		x.record.OriginPort = record.OriginPort
		x.bridge = &http.Server{Handler: http.HandlerFunc(x.serve), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
		go func() { _ = x.bridge.Serve(socket) }()
		session, e := provider.Start(r.ctx, record, "http://"+socket.Addr().String())
		if e != nil {
			x.bridge.Close()
			if existing, readErr := store.ReadContext(r.ctx, record.ID); readErr == nil && existing.Generation == record.Generation {
				record.ProviderOwner = existing.ProviderOwner
				record.URL = existing.URL
			}
			record.State = "recovery_required"
			record.Reason = e.Code
			_ = store.Write(record)
			return record.Public, e
		}
		x.provider = session
		u, err := url.Parse(session.URL())
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
			_ = session.Stop(context.Background())
			x.bridge.Close()
			return record.Public, expose.Failure("invalid_provider_url")
		}
		record.URL = strings.TrimSuffix(u.String(), "/")
		record.ProviderOwner = session.Owner()
	}
	activeRecord := record
	activeRecord.Daemon = r.attemptID
	activeRecord.State = "active"
	activeRecord.Reason = ""
	if e := store.Write(activeRecord); e != nil {
		_ = x.sessions.Close(context.Background())
		if x.bridge != nil {
			x.bridge.Close()
		}
		if x.provider != nil {
			_ = x.provider.Stop(context.Background())
		}
		return record.Public, e
	}
	// Provider traffic can arrive as soon as its session starts. Publish one
	// complete record only after the active state is durable.
	x.mu.Lock()
	x.record = activeRecord
	x.mu.Unlock()
	r.exposures[q.ID] = x
	started = true
	return activeRecord.Public, nil
}
func itoa(number int) string { return strconv.Itoa(number) }

// bindOrigin opens the reserved origin port. The command that reserved it could
// only observe that it was free, and another program may have taken it since.
// The reservation then moves to a port this process already holds open.
func (r *networkRuntime) bindOrigin(record *expose.Record) (net.Listener, *protocol.Error) {
	listen := func(port int) (net.Listener, error) {
		return net.Listen("tcp4", net.JoinHostPort("127.0.0.1", itoa(port)))
	}
	socket, err := listen(record.OriginPort)
	if err == nil {
		return socket, nil
	}
	if !ports.BindAddressInUse(err) {
		return nil, expose.Failure("origin_bind_failed")
	}
	// Release accepts any reserved port while the record names none, so an
	// interruption or failure between these writes cannot strand the reservation.
	store := expose.Store{Data: r.manager.Data}
	record.OriginPort = 0
	if e := store.Write(*record); e != nil {
		return nil, e
	}
	registry := r.manager.portStore()
	e := registry.Update(r.ctx, func(st *ports.State) (bool, *protocol.Error) {
		port, e := originPort(st, func(port int) (bool, *protocol.Error) {
			if free, e := registry.Available(port); e != nil || !free {
				return false, e
			}
			socket, err = listen(port)
			if err != nil && !ports.BindAddressInUse(err) {
				return false, expose.Failure("origin_bind_failed")
			}
			return err == nil, nil
		})
		if e != nil {
			return false, e
		}
		record.OriginPort = port
		return st.Reference(record.Reservation, port)
	})
	if e == nil {
		e = store.Write(*record)
	}
	if e != nil {
		if socket != nil {
			_ = socket.Close()
		}
		record.OriginPort = 0
		return nil, e
	}
	return socket, nil
}

// originPort returns the first unreserved origin port that take accepts.
func originPort(st *ports.State, take func(int) (bool, *protocol.Error)) (int, *protocol.Error) {
	used := map[int]bool{}
	for _, a := range st.Assignments {
		used[a.Port] = true
	}
	for _, r := range st.Reservations {
		used[r.Port] = true
	}
	for port := 34000; port <= 39999; port++ {
		if used[port] {
			continue
		}
		if taken, e := take(port); e != nil || taken {
			return port, e
		}
	}
	return 0, proxyFailure("port_in_use")
}

func (x *exposureRuntime) valid() bool {
	item, listener, digest, e := x.owner.manager.exposureIdentity(context.Background(), x.record.Route)
	if e != nil || item.HostPolicy.Canonical() != x.record.Pin.HostPolicy.Canonical() || digest != x.record.Identity || listener.ID != x.record.Pin.ListenerID || listener.Generation != x.record.Pin.ListenerGeneration {
		return false
	}
	x.owner.mu.Lock()
	group := x.owner.groups[listener.ID]
	running := group != nil && group.record.State == "running" && group.record.EndedAt == nil
	x.owner.mu.Unlock()
	if !running {
		return false
	}
	st, e := x.owner.manager.portStore().Read()
	if e != nil || st.Network == nil {
		return false
	}
	pin := false
	for _, p := range st.Network.Pins {
		pin = pin || p == x.record.Pin
	}
	if !pin {
		return false
	}
	if x.record.Reservation != "" {
		reservation := st.Reservation(x.record.Reservation)
		if reservation == nil || reservation.Port != x.record.OriginPort {
			return false
		}
	}
	return true
}
func (x *exposureRuntime) authorized(request *http.Request) bool {
	if !x.record.Auth {
		return true
	}
	user, password, ok := request.BasicAuth()
	if !ok {
		return false
	}
	expected := sha256.Sum256([]byte(x.auth))
	actual := sha256.Sum256([]byte(user + ":" + password))
	return subtle.ConstantTimeCompare(expected[:], actual[:]) == 1
}
func (x *exposureRuntime) serve(w http.ResponseWriter, request *http.Request) {
	x.mu.Lock()
	active := x.record.State == "active"
	record := x.record
	x.mu.Unlock()
	if !active {
		writeProxyError(w, request, exposureUnavailablePage)
		return
	}
	u, e := url.Parse(record.URL)
	if e != nil {
		writeProxyError(w, request, exposureAddressMismatchPage)
		return
	}
	if record.Provider == "lan" && u.Scheme == "https" && request.TLS == nil {
		host, ok := requestHost(request.Host)
		if !ok || !strings.EqualFold(host, u.Hostname()) {
			writeProxyError(w, request, exposureAddressMismatchPage)
			return
		}
		// LAN terminates TLS here. Redirect to the committed HTTPS authority
		// before inspecting credentials; provider bridges terminate TLS upstream.
		redirect := *u
		redirect.Path, redirect.RawPath = request.URL.Path, request.URL.RawPath
		redirect.RawQuery, redirect.ForceQuery = request.URL.RawQuery, request.URL.ForceQuery
		http.Redirect(w, request, redirect.String(), http.StatusTemporaryRedirect)
		return
	}
	if !strings.EqualFold(request.Host, u.Host) {
		writeProxyError(w, request, exposureAddressMismatchPage)
		return
	}
	if request.TLS != nil && !strings.EqualFold(request.TLS.ServerName, u.Hostname()) {
		writeProxyError(w, request, exposureAddressMismatchPage)
		return
	}
	x.mu.Lock()
	authorized := x.authorized(request)
	x.mu.Unlock()
	if !authorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="devtools", charset="UTF-8"`)
		http.Error(w, "authentication required", 401)
		return
	}
	if !x.valid() {
		writeProxyError(w, request, exposureUnavailablePage)
		return
	}
	writer, req, end, ok := x.sessions.Begin(w, request)
	if !ok {
		writeProxyError(w, request, exposureUnavailablePage)
		return
	}
	defer end()
	scheme := u.Scheme
	if record.Provider == "lan" {
		scheme = "http"
		if request.TLS != nil {
			scheme = "https"
		}
	}
	req = req.WithContext(context.WithValue(req.Context(), ingressKey{}, publicIngress{Authority: u.Host, Scheme: scheme, Authenticated: record.Auth}))
	h := Handler{Transport: x.transport, observe: x.observe}
	h.forward(writer, req, record.Pin.Route.Key(), record.Pin.Port, record.Pin.HostPolicy)
}

func (x *exposureRuntime) stop(reason string) (expose.Public, *protocol.Error) {
	x.stopMu.Lock()
	defer x.stopMu.Unlock()
	x.mu.Lock()
	if x.record.State == "stopped" {
		value := x.record.Public
		x.mu.Unlock()
		return value, nil
	}
	x.record.State = "stopping"
	x.record.Reason = reason
	record := x.record
	x.mu.Unlock()
	store := expose.Store{Data: x.owner.manager.Data}
	writeErr := store.Write(record)
	// Revoke local work even if persisting the stop intent fails. A retry can
	// reconcile durable/provider state, but must not leave backend sockets open.
	closed := x.sessions.Close(context.Background())
	x.transport.CloseIdleConnections()
	if writeErr != nil {
		return record.Public, writeErr
	}
	if !closed {
		return record.Public, expose.Failure("stream_recovery_required")
	}
	if x.bridge != nil {
		_ = x.bridge.Close()
	}
	if x.provider != nil {
		if e := x.provider.Stop(context.Background()); e != nil {
			x.mu.Lock()
			x.record.State = "recovery_required"
			x.record.Reason = e.Code
			record = x.record
			x.mu.Unlock()
			_ = store.Write(record)
			return record.Public, e
		}
	}
	x.mu.Lock()
	x.auth = ""
	x.record.State = "stopped"
	now := time.Now().UTC()
	x.record.EndedAt = &now
	if reason != "stop_requested" {
		x.record.EndedAt = nil
		x.record.State = "recovery_required"
		if reason == "daemon_stopped" && x.record.Auth {
			x.record.State = "auth_required"
		}
	}
	x.record.Reason = reason
	record = x.record
	x.mu.Unlock()
	if e := store.Write(record); e != nil {
		if record.State == "stopped" {
			x.mu.Lock()
			x.record.State = "stopping"
			x.record.EndedAt = nil
			x.mu.Unlock()
		}
		return record.Public, e
	}
	return record.Public, nil
}
func (r *networkRuntime) watchExposures(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		r.exposureMu.Lock()
		entries := []*exposureRuntime{}
		for _, x := range r.exposures {
			entries = append(entries, x)
		}
		r.exposureMu.Unlock()
		for _, x := range entries {
			if !x.active() {
				continue
			}
			reason := ""
			if !x.valid() {
				reason = "exposure_identity_changed"
			}
			if reason != "" {
				go func() { _, _ = x.stop(reason) }()
			} else if x.provider != nil {
				go x.probe(ctx)
			}
		}
	}
}

func (x *exposureRuntime) active() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.record.State == "active"
}

// probe ends the exposure when its provider no longer serves it. Providers
// limit their own requests. A slow computer must not end a working exposure,
// so there is no shorter limit here; the next probe waits for this one.
func (x *exposureRuntime) probe(ctx context.Context) {
	if !x.probing.CompareAndSwap(false, true) {
		return
	}
	defer x.probing.Store(false)
	if x.provider.Alive(ctx) || ctx.Err() != nil || !x.active() {
		return
	}
	_, _ = x.stop("provider_unavailable")
}

func (r *networkRuntime) lanExposure(host, listener string) *exposureRuntime {
	r.exposureMu.Lock()
	defer r.exposureMu.Unlock()
	for _, x := range r.exposures {
		x.mu.Lock()
		match := x.record.Provider == "lan" && x.record.State == "active" && x.record.Host == host && x.record.Listener == listener
		x.mu.Unlock()
		if match {
			return x
		}
	}
	return nil
}
