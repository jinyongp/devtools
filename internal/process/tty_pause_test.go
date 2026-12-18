//go:build linux || darwin

package process

import (
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const pauseRounds = 200

// The caller resumes the service as soon as PauseForegroundJob returns, so it
// must not return until the job has actually been stopped and continued.
func TestPauseForegroundJobReturnsOnlyAfterContinue(t *testing.T) {
	if os.Getenv("DEVTOOLS_TEST_PAUSE_CHILD") == "1" {
		out := os.NewFile(3, "events")
		pause := func(rounds int) {
			for range rounds {
				_, _ = out.Write([]byte{'p'})
				if err := PauseForegroundJob(); err != nil {
					os.Exit(1)
				}
				_, _ = out.Write([]byte{'r'})
			}
		}
		// The kernel stops the job from whichever thread takes the signal,
		// usually the main one. Two threads held at once guarantee that one
		// half of the rounds runs apart from it, as the CLI client can.
		runtime.LockOSThread()
		pause(pauseRounds / 2)
		done := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			pause(pauseRounds / 2)
			close(done)
		}()
		<-done
		os.Exit(0)
	}
	events, childEvents, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	child := exec.Command(os.Args[0], "-test.run=^TestPauseForegroundJobReturnsOnlyAfterContinue$")
	child.Env = append(os.Environ(), "DEVTOOLS_TEST_PAUSE_CHILD=1")
	child.ExtraFiles = []*os.File{childEvents}
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	_ = childEvents.Close()
	defer func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	}()
	expect := func(want byte) {
		t.Helper()
		got := []byte{0}
		if _, err := io.ReadFull(events, got); err != nil || got[0] != want {
			t.Fatalf("event = %q, %v; want %q", got, err, want)
		}
	}
	early := 0
	for round := range pauseRounds {
		expect('p')
		var status syscall.WaitStatus
		for {
			_, err := syscall.Wait4(child.Process.Pid, &status, syscall.WUNTRACED, nil)
			if err == nil {
				break
			}
			if err != syscall.EINTR {
				t.Fatal(err)
			}
		}
		// Darwin's Stopped() leaves out SIGSTOP; the low byte marks a stop on
		// both systems.
		if status&0xff != 0x7f {
			t.Fatalf("child ran on without stopping: exit %d in round %d after %d early returns", status.ExitStatus(), round, early)
		}
		pending := []unix.PollFd{{Fd: int32(events.Fd()), Events: unix.POLLIN}}
		ready, err := unix.Poll(pending, 0)
		// The child's stop and continue signals can interrupt the poll; asking
		// again with the same zero timeout observes the same state.
		for err == syscall.EINTR {
			ready, err = unix.Poll(pending, 0)
		}
		if err != nil {
			t.Fatal(err)
		}
		if ready != 0 {
			early++
		}
		if err := child.Process.Signal(syscall.SIGCONT); err != nil {
			t.Fatal(err)
		}
		expect('r')
	}
	if early != 0 {
		t.Fatalf("returned before the job stopped in %d of %d pauses", early, pauseRounds)
	}
}
