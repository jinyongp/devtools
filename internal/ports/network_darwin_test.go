//go:build darwin

package ports

import (
	"errors"
	"net"
	"os"
	"strconv"
	"syscall"
	"testing"
)

func TestDarwinLowPortAvailabilityDoesNotRequireSpecificBindPrivilege(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged process")
	}
	for _, port := range []int{80, 443} {
		// Either occupied or available is valid; lack of permission to bind an
		// unrelated specific address must not become a storage error.
		if _, err := Available(port); err != nil {
			t.Fatalf("low port %d: %v", port, err)
		}
	}
}

func TestDarwinExclusiveWildcardProbeDetectsSpecificListener(t *testing.T) {
	for _, target := range []probeAddress{{"tcp4", "127.0.0.1"}, {"tcp6", "::1"}} {
		t.Run(target.network, func(t *testing.T) {
			listener, err := net.Listen(target.network, net.JoinHostPort(target.host, "0"))
			if err != nil {
				t.Skipf("address unavailable: %v", err)
			}
			defer listener.Close()
			port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
			wildcard := "0.0.0.0"
			if target.network == "tcp6" {
				wildcard = "::"
			}
			probe, err := listenExclusiveAvailability(probeAddress{target.network, wildcard}, port)
			if probe != nil {
				probe.Close()
			}
			if !errors.Is(err, syscall.EADDRINUSE) {
				t.Fatalf("specific listener missed by exclusive wildcard probe: %v", err)
			}
		})
	}
}

func TestDarwinWildcardListenerRefusesAServedPort(t *testing.T) {
	for _, holder := range []probeAddress{{"tcp4", "0.0.0.0"}, {"tcp4", "127.0.0.1"}, {"tcp6", "::1"}, {"tcp", "0.0.0.0"}} {
		for _, wildcard := range []string{"0.0.0.0", "::"} {
			t.Run(holder.network+" "+holder.host+" before "+wildcard, func(t *testing.T) {
				held, err := net.Listen(holder.network, net.JoinHostPort(holder.host, "0"))
				if err != nil {
					t.Skipf("address unavailable: %v", err)
				}
				defer held.Close()
				address := net.JoinHostPort(wildcard, strconv.Itoa(held.Addr().(*net.TCPAddr).Port))
				if opened, err := ListenTCP(t.Context(), "tcp", address); err == nil || !BindAddressInUse(err) {
					if opened != nil {
						opened.Close()
					}
					t.Fatalf("opened a port that another listener serves: %v", err)
				}
				held.Close()
				opened, err := ListenTCP(t.Context(), "tcp", address)
				if err != nil {
					t.Fatalf("released port stayed busy: %v", err)
				}
				opened.Close()
			})
		}
	}
}

// A restarted proxy meets the connections its previous listener closed.
func TestDarwinWildcardListenerReopensAfterClosingConnections(t *testing.T) {
	first, err := ListenTCP(t.Context(), "tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	port := strconv.Itoa(first.Addr().(*net.TCPAddr).Port)
	client, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := first.Accept()
	if err != nil {
		t.Fatal(err)
	}
	// The client stays open, so the server side is left waiting for it.
	server.Close()
	first.Close()
	if probe, err := listenExclusiveAvailability(probeAddress{"tcp4", "0.0.0.0"}, port); err == nil {
		probe.Close()
		t.Log("the closed connection did not occupy the port")
	}
	second, err := ListenTCP(t.Context(), "tcp", net.JoinHostPort("0.0.0.0", port))
	if err != nil {
		t.Fatalf("closed connections blocked the restart: %v", err)
	}
	second.Close()
}
