package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestDockerServiceReadiness runs a Docker mode service command and checks
// that readiness follows the running process, not a leftover record.
func TestDockerServiceReadiness(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Docker mode services run inside the Linux image")
	}
	for _, role := range []string{"serve", "controller"} {
		for _, long := range []bool{false, true} {
			t.Run(role+"/long_root="+strconv.FormatBool(long), func(t *testing.T) {
				root := privateTempDir(t)
				if long {
					// Longer than any Unix socket path limit, as on macOS runners.
					root = filepath.Join(root, strings.Repeat("r", 120))
					if err := os.MkdirAll(root, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				testDockerService(t, role, root)
			})
		}
	}
}

func testDockerService(t *testing.T, role, root string) {
	// Callers select the root in argv. The serving and checking processes are
	// separate Apps, as they are separate processes in practice.
	server, client := testApp(t), testApp(t)
	t.Cleanup(func() {
		// A long root's sockets live in a short private directory outside it;
		// the lock file stays there by design, so the test removes it.
		paths := testApp(t)
		paths.isolatedRoot = root
		for _, service := range dockerServices {
			if path, err := paths.dockerSocket(service, false); err == nil && !strings.HasPrefix(path, root) {
				_ = os.RemoveAll(filepath.Dir(path))
			}
		}
	})
	check := func() (int, string) {
		code, out, diagnostic := invoke(t, client, "", "--format", "json", "--isolated-root", root, "docker", role, "check")
		return code, out + diagnostic
	}
	if code, out := check(); code != 3 || !strings.Contains(out, `"docker_service_unavailable"`) || !strings.Contains(out, `"docker","compose","logs"`) {
		t.Fatalf("check before start: %d %s", code, out)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	var out, diagnostic bytes.Buffer
	go func() {
		done <- server.Run(ctx, []string{"--format", "json", "--isolated-root", root, "docker", role}, IO{In: strings.NewReader(""), Out: &out, Err: &diagnostic})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case code := <-done:
			t.Fatalf("service exited before it was ready: %d %s %s", code, out.String(), diagnostic.String())
		default:
		}
		c, o := check()
		if c == 0 && strings.Contains(o, `"role":"`+role+`"`) && strings.Contains(o, `"pid":`+strconv.Itoa(os.Getpid())) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("service never became ready: %d %s", c, o)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A second instance must neither take over nor remove the live socket,
	// and its guidance must inspect the same isolated root.
	c, o, d := invoke(t, client, "", "--format", "json", "--isolated-root", root, "docker", role)
	var refused struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				Remedies []struct {
					Argv []string `json:"argv"`
				} `json:"remedies"`
			} `json:"details"`
		} `json:"error"`
	}
	if c != 3 || json.Unmarshal([]byte(o+d), &refused) != nil || refused.Error.Code != "docker_service_running" || len(refused.Error.Details.Remedies) != 1 {
		t.Fatalf("second instance: %d %s %s", c, o, d)
	}
	argv := refused.Error.Details.Remedies[0].Argv
	if len(argv) < 2 || argv[0] != "devtools" {
		t.Fatalf("remedy argv %q", argv)
	}
	if c, o, d := invoke(t, client, "", append([]string{"--format", "json"}, argv[1:]...)...); c != 0 || !strings.Contains(o, `"role":"`+role+`"`) {
		t.Fatalf("suggested %q did not find the live service: %d %s %s", argv, c, o, d)
	}
	cancel()
	if code := <-done; code != 0 || !strings.Contains(out.String(), `"stopped":true`) || !strings.Contains(diagnostic.String(), "ready") {
		t.Fatalf("service exit: %d %s %s", code, out.String(), diagnostic.String())
	}
	if c, o := check(); c != 3 {
		t.Fatalf("check after stop: %d %s", c, o)
	}
}
