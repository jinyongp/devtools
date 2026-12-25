package entrance

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/ca"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/testfs"
)

func root(t *testing.T) string {
	t.Helper()
	path := filepath.Join(testfs.TempDir(t), "private")
	r, err := platformfs.OpenRoot(path, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	return path
}

func authority(t *testing.T, localhost bool) *ca.Authority {
	t.Helper()
	a, _, failure := (ca.Store{Data: root(t), Localhost: localhost}).Init(context.Background())
	if failure != nil {
		t.Fatal(failure)
	}
	return a
}

// echo is a gateway that answers TLS for host and returns what it is sent
// once the client finished, prefixed with its name.
func echo(t *testing.T, a *ca.Authority, host, name string) (netip.AddrPort, net.Listener) {
	t.Helper()
	leaf, failure := a.Leaf(host, time.Now())
	if failure != nil {
		t.Fatal(failure)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				secure := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{leaf}})
				body, _ := io.ReadAll(secure)
				_, _ = io.WriteString(secure, name+":"+string(body))
				_ = secure.CloseWrite()
			}()
		}
	}()
	return netip.MustParseAddrPort(listener.Addr().String()), listener
}

func ask(address string, a *ca.Authority, host, body string) (string, error) {
	roots := x509.NewCertPool()
	roots.AddCert(a.Certificate)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", address, &tls.Config{RootCAs: roots, ServerName: host})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, body); err != nil {
		return "", err
	}
	if err := conn.CloseWrite(); err != nil {
		return "", err
	}
	answer, err := io.ReadAll(conn)
	return string(answer), err
}

func TestServerPassesConnectionsByHost(t *testing.T) {
	shared := authority(t, true)
	store := Store{Root: root(t)}
	for _, name := range []string{"one", "two"} {
		upstream, _ := echo(t, shared, name+".localhost", name)
		if err := store.Register(context.Background(), Registration{Project: name, Upstream: upstream, Hosts: []string{name + ".localhost"}}); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- (&Server{Store: store, Idle: time.Hour, Check: time.Hour}).Serve(ctx, listener)
	}()
	address := listener.Addr().String()
	// More than one TLS record each way.
	body := strings.Repeat("x", 100_000)
	for _, name := range []string{"one", "two"} {
		if got, err := ask(address, shared, name+".localhost", body); err != nil || got != name+":"+body {
			t.Fatalf("%s: %d bytes, %v", name, len(got), err)
		}
	}
	if got, err := ask(address, shared, "three.localhost", "x"); err == nil {
		t.Fatalf("an unregistered host answered %q", got)
	}
	// Nothing but TLS with a host name is passed on.
	plain, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(plain, "GET / HTTP/1.1\r\nHost: one.localhost\r\n\r\n")
	_ = plain.SetDeadline(time.Now().Add(5 * time.Second))
	if answer, _ := io.ReadAll(plain); len(answer) != 0 {
		t.Fatalf("plain HTTP answered %q", answer)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestServerEndsOnceNoGatewayAnswers(t *testing.T) {
	shared := authority(t, true)
	store := Store{Root: root(t)}
	upstream, gateway := echo(t, shared, "one.localhost", "one")
	if err := store.Register(context.Background(), Registration{Project: "one", Upstream: upstream, Hosts: []string{"one.localhost"}}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- (&Server{Store: store, Idle: 300 * time.Millisecond, Check: 20 * time.Millisecond}).Serve(context.Background(), listener)
	}()
	select {
	case err := <-done:
		t.Fatalf("ended while a gateway answers: %v", err)
	case <-time.After(time.Second):
	}
	_ = gateway.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still running without a gateway")
	}
}

func TestHostStaysWithTheRunningProject(t *testing.T) {
	running := map[string]bool{"10.0.0.1:8443": true}
	store := Store{Root: root(t), Alive: func(a netip.AddrPort) bool { return running[a.String()] }}
	register := func(project, upstream string, hosts ...string) error {
		return store.Register(context.Background(), Registration{Project: project, Upstream: netip.MustParseAddrPort(upstream), Hosts: hosts})
	}
	if err := register("one", "10.0.0.1:8443", "a.localhost", "shared.localhost"); err != nil {
		t.Fatal(err)
	}
	var taken *TakenError
	if err := register("two", "10.0.0.2:8443", "b.localhost", "shared.localhost"); !errors.As(err, &taken) || taken.Host != "shared.localhost" || taken.Project != "one" {
		t.Fatalf("a running project lost its host: %v", err)
	}
	// The same project moves freely, such as after its gateway was recreated.
	if err := register("one", "10.0.0.3:8443", "a.localhost", "shared.localhost"); err != nil {
		t.Fatal(err)
	}
	if err := register("two", "10.0.0.2:8443", "b.localhost", "shared.localhost"); err != nil {
		t.Fatalf("a stopped project kept its host: %v", err)
	}
	server := Server{Store: store}
	if address, ok := server.upstream("shared.localhost"); !ok || address.String() != "10.0.0.2:8443" {
		t.Fatalf("shared.localhost goes to %v", address)
	}
	if _, ok := server.upstream("a.localhost"); ok {
		t.Fatal("a replaced registration still serves")
	}
	// The address of a removed gateway answers again as another project's.
	running["10.0.0.2:8443"] = true
	if err := register("three", "10.0.0.2:8443", "shared.localhost"); err != nil {
		t.Fatalf("a removed project kept its host through its old address: %v", err)
	}
}
