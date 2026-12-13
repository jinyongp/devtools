package process

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// A container entry point cannot stop itself, so the pause must not wait for a
// continue that never comes.
func TestPauseForegroundJobReturnsInAnInitProcess(t *testing.T) {
	if os.Getenv("DEVTOOLS_TEST_PAUSE_INIT") == "1" {
		if os.Getpid() != 1 || PauseForegroundJob() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPauseForegroundJobReturnsInAnInitProcess$")
	child.Env = append(os.Environ(), "DEVTOOLS_TEST_PAUSE_INIT=1")
	child.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:     true,
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID,
		UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}},
	}
	if err := child.Start(); err != nil {
		t.Skipf("cannot create a PID namespace: %v", err)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err, ctx.Err())
	}
}
