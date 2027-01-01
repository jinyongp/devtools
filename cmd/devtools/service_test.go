//go:build !windows

package main

import (
	"fmt"
	"net"
	"strings"
	"testing"
)

// TestServiceThatEndsAtOnce runs a command that has a port and ends before
// anything else happens. Each run takes three processes.
func TestServiceThatEndsAtOnce(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	p := newPlace(t, fmt.Sprintf(`profile = "shop"
[ports.web]
port = %d
range = [20000, 65000]
[commands.probe]
exec = ["sh", "-c", 'echo "port $PORT: $*"', "probe"]
serve = ["web"]
bind = { PORT = { port = "web" } }
`, port), map[string]string{})
	want := fmt.Sprintf("port %d: --proxy --help", port)
	for range 10 {
		output, code := p.try("", "run", "--proxy=false", "probe", "--proxy", "--help")
		if code != 0 || strings.TrimSpace(output) != want {
			t.Fatalf("exit code %d: %s", code, output)
		}
		p.devtools("", "proxy", "status")
	}
}
