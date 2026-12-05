//go:build !windows

package privilege

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/protocol"
)

func TestUnixHelperCancellationWhileDescendantKeepsStdout(t *testing.T) {
	for _, tc := range []struct {
		name, trap string
		grace      time.Duration
		unsettled  bool
	}{
		{name: "graceful", trap: "trap 'exit 0' TERM", grace: 1500 * time.Millisecond},
		{name: "ignores TERM", trap: "trap '' TERM", grace: 4 * time.Second, unsettled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			shim := filepath.Join(dir, "sudo")
			ready := filepath.Join(dir, "child.pid")
			t.Setenv("DVT_HELPER_TEST_PID", ready)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			script := "#!/bin/sh\n" + tc.trap + "\n/bin/sleep 15 &\nprintf '%s\\n' \"$!\" > \"$DVT_HELPER_TEST_PID\"\nwait\n"
			if err := os.WriteFile(shim, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			finished := make(chan *protocol.Error, 1)
			go func() { finished <- runPlatform(ctx, "hosts", []byte("{}"), true, shim) }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				body, _ := os.ReadFile(ready)
				pid, err := strconv.Atoi(strings.TrimSpace(string(body)))
				if err == nil && pid > 0 {
					defer syscall.Kill(pid, syscall.SIGKILL)
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("sudo fixture did not start")
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			select {
			case e := <-finished:
				if e == nil || e.Code != "canceled" || (e.Details["effects"] == "unknown") != tc.unsettled {
					t.Fatal(e)
				}
			case <-time.After(tc.grace):
				t.Fatal("helper cancellation waited for the descendant's stdout")
			}
		})
	}
}

func TestUnixHostsHelperReportsLockTimeout(t *testing.T) {
	dir := t.TempDir()
	shim := filepath.Join(dir, "sudo")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := "#!/bin/sh\nexit " + strconv.Itoa(HostsLockTimeoutExitCode) + "\n"
	if err := os.WriteFile(shim, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if e := runPlatform(context.Background(), "hosts", []byte("{}"), false, shim); e == nil || e.Code != "hosts_busy" {
		t.Fatal(e)
	}
	if e := runPlatform(context.Background(), "netsetup", []byte("{}"), false, shim); e == nil || e.Code != "permission_required" {
		t.Fatal(e)
	}
}
