package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/ca"
	"github.com/jinyongp/devtools/internal/protocol"
)

func TestGatewayServesComposeProxiesAndDashboard(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			connection, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer connection.Close()
			_, _ = io.WriteString(connection, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_, _ = io.CopyN(connection, connection, 4)
			return
		}
		fmt.Fprintf(w, "%s %s %s", r.Host, r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-Proto"))
	}))
	defer backend.Close()
	backendPort := backend.Listener.Addr().(*net.TCPAddr).Port
	closed, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()

	authority, _, e := (ca.Store{Data: t.TempDir()}).Init(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	view := GatewayView{DashboardHost: "devtools.localhost", Local: true, Routes: []GatewayRoute{
		{Name: "web", Host: "web.localhost", Service: "127.0.0.1", Port: backendPort},
		{Name: "kept", Host: "kept.localhost", Service: "127.0.0.1", Port: backendPort, HostPolicy: "preserve"},
		{Name: "down", Host: "down.localhost", Service: "127.0.0.1", Port: closedPort, Start: []string{"dvt", "project", "up", "down"}},
		{Name: "gone", Host: "gone.localhost", Service: "devtools-test.invalid", Port: 80},
	}}
	var broken atomic.Pointer[protocol.Error]
	gateway := &Gateway{Authority: authority, Guide: []string{"dvt"}, View: func(context.Context) (GatewayView, *protocol.Error) {
		if e := broken.Load(); e != nil {
			return GatewayView{}, e
		}
		return view, nil
	}, Dashboard: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "dashboard ", r.Host) })}
	server := gateway.Server()
	server.ErrorLog = log.New(io.Discard, "", 0)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	defer server.Close()
	address, port := listener.Addr().String(), strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	roots := x509.NewCertPool()
	roots.AddCert(authority.Certificate)
	get := func(serverName, host string) (int, http.Header, string) {
		t.Helper()
		client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: serverName},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", address)
			}}}
		request, _ := http.NewRequest(http.MethodGet, "https://"+serverName+":"+port+"/", nil)
		request.Host = host
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, response.Header, string(body)
	}

	local := "127.0.0.1:" + strconv.Itoa(backendPort)
	if code, _, body := get("web.localhost", "web.localhost:"+port); code != 200 || body != local+" web.localhost:"+port+" https" {
		t.Fatalf("route: %d %s", code, body)
	}
	if code, _, body := get("kept.localhost", "kept.localhost:"+port); code != 200 || !strings.HasPrefix(body, "kept.localhost:"+port+" ") {
		t.Fatalf("preserved host: %d %s", code, body)
	}
	if code, _, body := get("devtools.localhost", "devtools.localhost:"+port); code != 200 || body != "dashboard devtools.localhost:"+port {
		t.Fatalf("dashboard: %d %s", code, body)
	}
	// A certificate for one host never reaches another through its Host.
	for _, host := range []string{"devtools.localhost:" + port, "other.localhost", "127.0.0.1"} {
		if code, _, body := get("web.localhost", host); code != 404 || !strings.Contains(body, "dvt project status") {
			t.Fatalf("Host %s: %d %s", host, code, body)
		}
	}
	if connection, err := tls.Dial("tcp", address, &tls.Config{RootCAs: roots, ServerName: "other.localhost"}); err == nil {
		_ = connection.Close()
		t.Fatal("a host without a route got a certificate")
	}
	if code, header, body := get("down.localhost", "down.localhost"); code != 502 || header.Get(proxyErrorHeader) != UpstreamConnectionRefused || !strings.Contains(body, "dvt project up down") || !strings.Contains(body, "0.0.0.0") {
		t.Fatalf("stopped service: %d %v %s", code, header, body)
	}
	if code, header, _ := get("gone.localhost", "gone.localhost"); code != 502 || header.Get(proxyErrorHeader) != UpstreamConnectionRefused {
		t.Fatalf("unresolved service: %d %v", code, header)
	}

	connection, err := tls.Dial("tcp", address, &tls.Config{RootCAs: roots, ServerName: "web.localhost"})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.WriteString(connection, "GET / HTTP/1.1\r\nHost: web.localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, nil)
	if err != nil || response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", response, err)
	}
	_, _ = io.WriteString(connection, "ping")
	echo := make([]byte, 4)
	if _, err := io.ReadFull(reader, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("upgraded stream: %q %v", echo, err)
	}

	// While the project file cannot be read, a host served before answers
	// with the page that says so, not a failed handshake.
	broken.Store(protocol.NewError("config_invalid", "devtools.toml cannot be read.", 3, nil))
	if code, _, _ := get("web.localhost", "web.localhost"); code != 503 {
		t.Fatalf("unreadable project: %d", code)
	}
	if connection, err := tls.Dial("tcp", address, &tls.Config{RootCAs: roots, ServerName: "never.localhost"}); err == nil {
		_ = connection.Close()
		t.Fatal("an unknown host got a certificate while the project is unreadable")
	}
	broken.Store(nil)

	// Published beyond loopback, an error page names no service.
	view.Local = false
	if code, header, body := get("down.localhost", "down.localhost"); code != 502 || header.Get(proxyErrorHeader) != genericProxyError || strings.Contains(body, "project up") {
		t.Fatalf("remote visitor: %d %v %s", code, header, body)
	}
}
