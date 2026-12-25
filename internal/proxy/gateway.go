package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/ca"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/protocol"
)

// GatewayRoute is one Compose proxy the Docker mode gateway serves.
type GatewayRoute struct {
	Name       string
	Host       string
	Service    string
	Port       int
	HostPolicy network.HostPolicy
	// Start is the command that starts the service.
	Start []string
}

// GatewayView is what the gateway serves for one request.
type GatewayView struct {
	DashboardHost string
	Routes        []GatewayRoute
	// Local is set when the host publishes the gateway only on loopback, so
	// every visitor is on that host or on the project network. Others do not
	// learn service names from an error page.
	Local bool
}

// Gateway serves the Compose proxies and the dashboard of one Docker mode
// project over HTTPS.
type Gateway struct {
	View      func(context.Context) (GatewayView, *protocol.Error)
	Dashboard http.Handler
	Authority *ca.Authority
	// Shared returns the certificate another authority signed for a served
	// host, or nil for one that Authority signs. It may be nil.
	Shared func(ctx context.Context, host string) *tls.Certificate
	// Guide is the host command prefix that runs dvt in this project.
	Guide []string

	forwarder    Handler
	mu           sync.Mutex
	certificates map[string]tls.Certificate
}

// Server returns the HTTPS server of the gateway; serve it with ServeTLS and
// empty file names.
func (g *Gateway) Server() *http.Server {
	dialer := newLoopbackDialer()
	dialer.services = true
	g.forwarder.Transport = upstreamTransport(dialer)
	g.certificates = map[string]tls.Certificate{}
	return &http.Server{Handler: g, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: g.certificate}}
}

func (v GatewayView) route(host string) *GatewayRoute {
	for i := range v.Routes {
		if v.Routes[i].Host == host {
			return &v.Routes[i]
		}
	}
	return nil
}

func (g *Gateway) certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	host := strings.ToLower(hello.ServerName)
	view, e := g.View(hello.Context())
	if e != nil {
		// A host served before still answers with the page that explains it.
		g.mu.Lock()
		defer g.mu.Unlock()
		if certificate, ok := g.certificates[host]; ok && certificate.Leaf != nil && time.Now().Before(certificate.Leaf.NotAfter) {
			return &certificate, nil
		}
		return nil, e
	}
	if host == "" || host != view.DashboardHost && view.route(host) == nil {
		return nil, errors.New("inactive TLS route")
	}
	if g.Shared != nil {
		if certificate := g.Shared(hello.Context(), host); certificate != nil {
			return certificate, nil
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	certificate, ok := g.certificates[host]
	if !ok || certificate.Leaf == nil || time.Until(certificate.Leaf.NotAfter) < 24*time.Hour {
		if certificate, e = g.Authority.Leaf(host, time.Now().UTC()); e != nil {
			return nil, e
		}
		g.certificates[host] = certificate
	}
	return &certificate, nil
}

func (g *Gateway) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	host, ok := requestHost(request.Host)
	if !ok || request.TLS == nil || !strings.EqualFold(request.TLS.ServerName, host) {
		writeProxyError(response, request, g.notFound())
		return
	}
	view, e := g.View(request.Context())
	if e != nil {
		writeProxyError(response, request, proxyErrorPage{Status: http.StatusServiceUnavailable, Title: "Route unavailable", Description: "The gateway could not read the project's routes.", Action: "Fix the condition the check reports, then reload.", CommandTitle: "Check Docker mode", CommandContext: gatewayContext, Commands: g.command("docker", "serve", "check")})
		return
	}
	if host == view.DashboardHost {
		g.Dashboard.ServeHTTP(response, request)
		return
	}
	route := view.route(host)
	if route == nil || !route.HostPolicy.Valid() {
		writeProxyError(response, request, g.notFound())
		return
	}
	address := net.JoinHostPort(route.Service, strconv.Itoa(route.Port))
	g.forwarder.forwardTo(response, request, "compose/"+route.Name, address, route.Port, route.HostPolicy, func(writer http.ResponseWriter, request *http.Request, category string) {
		g.failed(writer, request, category, *route, address, view.Local)
	})
}

const gatewayContext = "Run on the host, in any directory."

func (g *Gateway) command(args ...string) string {
	return strings.Join(append(append([]string{}, g.Guide...), args...), " ")
}

func (g *Gateway) notFound() proxyErrorPage {
	return proxyErrorPage{
		Status:         http.StatusNotFound,
		Title:          "Route not found",
		Description:    "This hostname is not a proxy of this project.",
		Action:         "Use an address the project status lists, then reload.",
		CommandTitle:   "List the project's addresses",
		CommandContext: gatewayContext,
		Commands:       g.command("project", "status"),
	}
}

func (g *Gateway) failed(response http.ResponseWriter, request *http.Request, category string, route GatewayRoute, address string, local bool) {
	page, ok := upstreamPages[category]
	if !ok {
		page = upstreamPages[UpstreamOther]
	}
	marker, timing := category, proxyTimingName+`;desc="`+category+`"`
	switch {
	case page.Status != 0:
		// The client sent a malformed request; the service is not involved.
	case !local:
		marker, timing = genericProxyError, proxyTimingName
		page = proxyErrorPage{Status: http.StatusBadGateway, Title: http.StatusText(http.StatusBadGateway), Description: "The devtools gateway could not complete this request.", Action: "Reload the page. If this continues, ask the owner of this address to check it on the devtools host."}
	case category == UpstreamConnectionRefused:
		page = proxyErrorPage{
			Status:         http.StatusBadGateway,
			Title:          "Service unavailable",
			Description:    "Nothing accepted the connection at " + address + " on the project network.",
			Action:         "The service is still starting or has stopped. Start it, then reload. If it is already running, make sure it listens on 0.0.0.0, not only on localhost, at this port.",
			CommandTitle:   "Start the service",
			CommandContext: gatewayContext,
			Commands:       strings.Join(route.Start, " "),
		}
	default:
		page.Status = http.StatusBadGateway
		page.CommandTitle, page.CommandContext, page.Commands = "Check the project's services", gatewayContext, g.command("project", "status")
	}
	response.Header().Set(proxyErrorHeader, marker)
	response.Header().Add("Server-Timing", timing)
	writeProxyError(response, request, page)
}
