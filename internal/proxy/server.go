package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/protocol"
)

type RouteLister interface {
	List(context.Context, string) ([]Item, *protocol.Error)
}

type Handler struct {
	Routes    RouteLister
	Transport http.RoundTripper
	Listener  string
	HTTPSPort int
	Guard     func(*http.Request, Item) bool
	observe   func(upstreamEvent)
}

func NewHandler(routes RouteLister) *Handler {
	return &Handler{Routes: routes, Transport: loopbackTransport()}
}

func (h *Handler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	host, ok := requestHost(request.Host)
	if !ok {
		writeProxyError(response, request, routeNotFoundPage)
		return
	}
	if request.TLS != nil && !strings.EqualFold(request.TLS.ServerName, host) {
		writeProxyError(response, request, routeNotFoundPage)
		return
	}
	decision, err := selectRoute(request.Context(), h.Routes, h.Listener, host)
	if err != nil {
		writeProxyError(response, request, routeUnavailablePage)
		return
	}
	if decision.matches == 0 {
		writeProxyError(response, request, routeNotFoundPage)
		return
	}
	if decision.matches != 1 || decision.item.Status != StatusReady || decision.item.TargetPort == nil || !decision.item.HostPolicy.Valid() {
		writeProxyError(response, request, routeUnavailablePage)
		return
	}
	if h.Guard != nil && !h.Guard(request, decision.item) {
		writeProxyError(response, request, routeNotSharedPage)
		return
	}
	if h.HTTPSPort > 0 && request.TLS == nil {
		authority := host
		if h.HTTPSPort != 443 {
			authority = net.JoinHostPort(host, fmt.Sprint(h.HTTPSPort))
		}
		redirect := *request.URL
		redirect.Scheme = "https"
		redirect.Host = authority
		http.Redirect(response, request, redirect.String(), http.StatusTemporaryRedirect)
		return
	}
	h.forward(response, request, decision.item.Ref().Key(), *decision.item.TargetPort, decision.item.HostPolicy)
}

func (h *Handler) forward(response http.ResponseWriter, request *http.Request, route string, port int, policy network.HostPolicy) {
	if !policy.Valid() {
		writeProxyError(response, request, routeUnavailablePage)
		return
	}
	local := net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
	h.forwardTo(response, request, route, local, port, policy, func(writer http.ResponseWriter, request *http.Request, category string) {
		writeUpstreamError(writer, request, category, h.Listener, local)
	})
}

// forwardTo sends the request to address. A rewritten Host names the backend
// as a loopback server on port wherever it runs, because development servers
// accept only that or the public name.
func (h *Handler) forwardTo(response http.ResponseWriter, request *http.Request, route, address string, port int, policy network.HostPolicy, failed func(http.ResponseWriter, *http.Request, string)) {
	target := &url.URL{Scheme: "http", Host: address}
	started := time.Now()
	attempt := &upstreamAttempt{next: h.Transport, client: request.Context()}
	if attempt.next == nil {
		attempt.next = http.DefaultTransport
	}
	observe := func(category, phase string, status int) {
		if h.observe == nil {
			return
		}
		safe := false
		switch request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
			safe = true
		}
		attempts, waited := attempt.stats.counts()
		family, _, _ := attempt.connection()
		h.observe(upstreamEvent{Route: route, Port: port, Category: category, Phase: phase, Status: status, Safe: safe, Elapsed: time.Since(started), Attempts: attempts, Waited: waited, Family: family})
	}
	request, attempt.single = holdBody(request)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(proxyRequest *httputil.ProxyRequest) {
			proxyRequest.SetURL(target)
			proxyRequest.SetXForwarded()
			proxyRequest.Out.Host = net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
			if policy == network.HostPreserve {
				proxyRequest.Out.Host = proxyRequest.In.Host
			}
			proxyRequest.Out.Header.Set("X-Forwarded-Host", proxyRequest.In.Host)
			scheme := "http"
			if proxyRequest.In.TLS != nil {
				scheme = "https"
			}
			proxyRequest.Out.Header.Set("X-Forwarded-Proto", scheme)
			if ingress, ok := proxyRequest.In.Context().Value(ingressKey{}).(publicIngress); ok {
				if policy == network.HostPreserve {
					proxyRequest.Out.Host = ingress.Authority
				}
				proxyRequest.Out.Header.Set("X-Forwarded-Host", ingress.Authority)
				proxyRequest.Out.Header.Set("X-Forwarded-Proto", ingress.Scheme)
				if ingress.Authenticated {
					proxyRequest.Out.Header.Del("Authorization")
				}
			}
			proxyRequest.Out.Header.Del("Forwarded")
		},
		Transport:     attempt,
		FlushInterval: -1,
		ErrorHandler: func(writer http.ResponseWriter, _ *http.Request, err error) {
			category, phase := attempt.classify(err)
			observe(category, phase, 0)
			if category == UpstreamClientCanceled {
				// Returning without a page would send an empty 200 to a
				// client that is still connected, for example while its
				// sharing session is revoked.
				panic(http.ErrAbortHandler)
			}
			failed(writer, request, category)
		},
		ModifyResponse: func(upstream *http.Response) error {
			// Only the proxy may claim to have generated a response.
			upstream.Header.Del(proxyErrorHeader)
			family, fresh, retried := attempt.connection()
			if retried {
				observe(UpstreamConnectRetried, UpstreamPhaseDial, 0)
			}
			if fresh && family == upstreamIPv6 {
				observe(UpstreamIPv6OnlyBackend, UpstreamPhaseDial, 0)
			}
			if upstream.StatusCode >= http.StatusInternalServerError {
				observe(UpstreamBackendStatus, "", upstream.StatusCode)
			}
			// An upgraded body is the backend connection itself and has to
			// stay writable.
			if upstream.StatusCode != http.StatusSwitchingProtocols {
				upstream.Body = &observedBody{ReadCloser: upstream.Body, failed: func(err error) {
					// The reverse proxy aborts the response after this read.
					if request.Context().Err() == nil && !errors.Is(err, context.Canceled) {
						observe(UpstreamResponseAborted, UpstreamPhaseStreamBody, 0)
					}
				}}
			}
			return nil
		},
	}
	proxy.ServeHTTP(response, request)
}

func requestHost(value string) (string, bool) {
	if value == "" {
		return "", false
	}
	host := value
	if strings.Contains(value, ":") {
		var err error
		host, _, err = net.SplitHostPort(value)
		if err != nil {
			return "", false
		}
	}
	host = strings.ToLower(host)
	return host, projectHost(host)
}

func projectHost(host string) bool {
	return network.ValidHost(host)
}

// loopbackTransport returns the connection pool of one listener or exposure,
// with its own record of which backends are down.
func loopbackTransport() *http.Transport { return upstreamTransport(newLoopbackDialer()) }

// idleBackendLimit gives up an idle connection before a development server does
// (Node and uvicorn default to 5s, gunicorn to 2s). A request with a body is not
// retried when the backend closes the connection it is written to.
var idleBackendLimit = time.Second

func upstreamTransport(dialer *loopbackDialer) *http.Transport {
	return &http.Transport{
		Proxy:             nil,
		DialContext:       dialer.DialContext,
		ForceAttemptHTTP2: false,
		// A page load fans out to many backend connections; keep them for the
		// burst instead of dialing each one again.
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     idleBackendLimit,
	}
}
