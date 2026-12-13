package proxy

import (
	_ "embed"
	"fmt"
	"html/template"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
)

//go:embed error_page.html
var proxyErrorHTML string

var proxyErrorTemplate = template.Must(template.New("proxy error").Parse(proxyErrorHTML))

type proxyErrorPage struct {
	Status         int
	Title          string
	Description    string
	Host           string
	Target         string
	Action         string
	CommandTitle   string
	CommandContext string
	Commands       string
	Note           string
}

var (
	routeNotFoundPage = proxyErrorPage{
		Status:         http.StatusNotFound,
		Title:          "Route not found",
		Description:    "This hostname is not available on this listener.",
		Action:         "Check the address and the routes configured for this listener. Use a hostname listed by devtools, then reload.",
		CommandTitle:   "Check routes and listeners",
		CommandContext: "Run on the devtools host.",
		Commands:       "devtools proxy list\ndevtools proxy status --all",
	}
	routeUnavailablePage = proxyErrorPage{
		Status:         http.StatusServiceUnavailable,
		Title:          "Route unavailable",
		Description:    "The proxy could not resolve a usable route for this hostname.",
		Action:         "Check for conflicting hostnames, missing port assignments, or invalid project configuration. Fix the reported route status, then reload.",
		CommandTitle:   "Check route status",
		CommandContext: "Run on the devtools host.",
		Commands:       "devtools proxy list\ndevtools proxy status --all",
	}
	routeNotSharedPage = proxyErrorPage{
		Status:         http.StatusForbidden,
		Title:          "Route is not shared",
		Description:    "This route is limited to local connections.",
		Action:         "Open the address on the devtools host. For access from another device, ask the owner to share the route and use its sharing URL.",
		CommandTitle:   "Check sharing",
		CommandContext: "Run on the devtools host.",
		Commands:       "devtools expose list",
	}
	exposureAddressMismatchPage = proxyErrorPage{
		Status:         http.StatusForbidden,
		Title:          "Sharing address mismatch",
		Description:    "This address is not valid for the shared route.",
		Action:         "Use the current sharing URL. The request hostname and TLS server name must match that address.",
		CommandTitle:   "Find the sharing URL",
		CommandContext: "Run on the devtools host.",
		Commands:       "devtools expose list",
	}
	exposureUnavailablePage = proxyErrorPage{
		Status:         http.StatusServiceUnavailable,
		Title:          "Shared route unavailable",
		Description:    "This shared route is inactive or no longer matches its source.",
		Action:         "Ask the owner to check the sharing session and route status on the devtools host. Restore the route or start a new sharing session as needed.",
		CommandTitle:   "Check shared routes",
		CommandContext: "Run on the devtools host.",
		Commands:       "devtools expose list\ndevtools proxy list",
	}
)

// A response the proxy generated for a failed request is marked with these, so
// it can be told apart from the backend's own error response.
const (
	proxyErrorHeader = "X-Devtools-Proxy-Error"
	proxyTimingName  = "devtools-proxy"
	// genericProxyError replaces the category for remote visitors.
	genericProxyError = "proxy"
)

const resubmitAdvice = " If you were submitting data, check whether it was applied before sending it again."

// upstreamPages explain each failure category to a local visitor. Categories
// without an entry use the UpstreamOther page.
var upstreamPages = map[string]proxyErrorPage{
	UpstreamConnectionRefused: {
		Title:          "Backend unavailable",
		Description:    "Nothing accepted the connection on the backend port.",
		Action:         "The server is still starting or has stopped. Start it, then reload. If it is already running, make sure it listens on 127.0.0.1 or ::1 at this port.",
		CommandTitle:   "Start the server",
		CommandContext: "Run from your project directory.",
		Commands:       "devtools run --proxy <command>",
		Note:           "Replace <command> with your server command.",
	},
	UpstreamConnectTimeout: {
		Title:       "Backend unavailable",
		Description: "The backend port did not accept the connection in time.",
		Action:      "The server may be busy or stalled. Check its logs, then reload.",
	},
	UpstreamAddressUnavailable: {
		Title:       "Backend unavailable",
		Description: "The proxy could not open a local connection to the backend.",
		Action:      "The devtools host may be out of local ports. Wait a moment, then reload.",
	},
	UpstreamConnectionReset: {
		Title:       "Backend connection closed",
		Description: "The server reset the connection before responding.",
		Action:      "Check the server logs, then reload." + resubmitAdvice,
	},
	UpstreamUnexpectedEOF: {
		Title:       "Backend connection closed",
		Description: "The server closed the connection before responding.",
		Action:      "Check the server logs, then reload." + resubmitAdvice,
	},
	UpstreamReusedConnectionClosed: {
		Title:       "Backend connection closed",
		Description: "The server closed an idle connection as the proxy reused it.",
		Action:      "Reload the page." + resubmitAdvice,
	},
	UpstreamUpgradeFailed: {
		Title:       "Backend upgrade failed",
		Description: "The server did not complete the protocol upgrade.",
		Action:      "Check the server's WebSocket handling and logs, then reload.",
	},
	UpstreamClientProtocolError: {
		Status:      http.StatusBadRequest,
		Title:       "Invalid request",
		Description: "The proxy could not forward this request because its Upgrade header or body is malformed.",
		Action:      "Correct the request in the client that sent it, then send it again.",
	},
	UpstreamOther: {
		Title:       "Backend request failed",
		Description: "The proxy could not get a response from the backend.",
		Action:      "Check the server logs, then reload.",
	},
}

// localRequest reports a visitor on the devtools host. Sharing traffic is
// remote even though a tunnel provider connects from a loopback address.
func localRequest(request *http.Request) bool {
	if _, shared := request.Context().Value(ingressKey{}).(publicIngress); shared {
		return false
	}
	host, _, err := net.SplitHostPort(request.RemoteAddr)
	return err == nil && net.ParseIP(host).IsLoopback()
}

// writeUpstreamError explains a failed forwarded request. Only a local visitor
// learns the category and the backend address. listener is empty for the single
// legacy daemon.
func writeUpstreamError(response http.ResponseWriter, request *http.Request, category, listener, target string) {
	page, ok := upstreamPages[category]
	if !ok {
		page = upstreamPages[UpstreamOther]
	}
	if page.Status == 0 {
		page.Status = http.StatusBadGateway
		page.Target = target
		if page.Commands == "" {
			page.CommandTitle = "Check recorded failures"
			page.CommandContext = "Run on the devtools host."
			page.Commands = "devtools proxy errors"
			if listener != "" {
				page.Commands += " --listener " + listener
			}
		}
	}
	marker, timing := category, proxyTimingName+`;desc="`+category+`"`
	if !localRequest(request) {
		marker, timing = genericProxyError, proxyTimingName
		page = proxyErrorPage{
			Status:      page.Status,
			Title:       http.StatusText(page.Status),
			Description: "The devtools proxy could not complete this request.",
			Action:      "Reload the page. If this continues, ask the owner of this address to check it on the devtools host.",
		}
	}
	response.Header().Set(proxyErrorHeader, marker)
	response.Header().Add("Server-Timing", timing)
	writeProxyError(response, request, page)
}

func writeProxyError(response http.ResponseWriter, request *http.Request, page proxyErrorPage) {
	page.Host = request.Host
	if page.Host == "" {
		page.Host = "(not provided)"
	}
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Add("Vary", "Accept")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	if !acceptsHTML(request) {
		var body strings.Builder
		fmt.Fprintf(&body, "%d %s\n\n%s\n\nHost: %s\n", page.Status, page.Title, page.Description, page.Host)
		if page.Target != "" {
			fmt.Fprintf(&body, "Backend (on devtools host): %s\n", page.Target)
		}
		fmt.Fprintf(&body, "\n%s\n", page.Action)
		if page.Commands != "" {
			fmt.Fprintf(&body, "\n%s\n%s\n%s\n", page.CommandTitle, page.CommandContext, page.Commands)
		}
		if page.Note != "" {
			fmt.Fprintln(&body, page.Note)
		}
		body.WriteString("\nRetry once the issue is resolved.")

		http.Error(response, body.String(), page.Status)
		return
	}
	response.Header().Set("Content-Type", "text/html; charset=utf-8")
	response.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	response.WriteHeader(page.Status)
	_ = proxyErrorTemplate.Execute(response, page)
}

func acceptsHTML(request *http.Request) bool {
	for _, header := range request.Header.Values("Accept") {
		for _, value := range strings.Split(header, ",") {
			mediaType, parameters, err := mime.ParseMediaType(value)
			if err != nil || mediaType != "text/html" {
				continue
			}
			if quality, ok := parameters["q"]; ok {
				q, err := strconv.ParseFloat(quality, 64)
				if err != nil || !(q > 0 && q <= 1) {
					continue
				}
			}
			return true
		}
	}
	return false
}
