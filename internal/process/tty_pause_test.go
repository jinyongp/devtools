//go:build linux || darwin

package process

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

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
	var stacks bytes.Buffer
	child.Stderr = &stacks
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	_ = childEvents.Close()
	var seen atomic.Int64
	explained := make(chan struct{})
	stuck := time.AfterFunc(time.Minute, func() {
		defer close(explained)
		explainStuck(t, child.Process, &seen)
	})
	defer func() {
		if !stuck.Stop() {
			<-explained
		}
		_ = child.Process.Kill()
		_ = child.Wait()
		if stacks.Len() != 0 {
			t.Logf("child:\n%s", stacks.Bytes())
		}
	}()
	expect := func(want byte) {
		t.Helper()
		got := []byte{0}
		if _, err := io.ReadFull(events, got); err != nil || got[0] != want {
			t.Fatalf("event %d = %q, %v; want %q", seen.Load(), got, err, want)
		}
		seen.Add(1)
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

// explainStuck tells where the threads of a child are that does not go on, and
// whether it needs another signal. It ends the child.
func explainStuck(t *testing.T, child *os.Process, seen *atomic.Int64) {
	pid, before := strconv.Itoa(child.Pid), seen.Load()
	looks := [][]string{{"ps", "-L", "-o", "pid,tid,stat,wchan,comm", "-p", pid}}
	if runtime.GOOS == "darwin" {
		looks = [][]string{{"ps", "-M", "-p", pid}, {"sample", pid, "1", "-mayDie"}}
	}
	for _, look := range looks {
		output, err := exec.Command(look[0], look[1:]...).CombinedOutput()
		t.Logf("%v: %v\n%s", look, err, output)
	}
	_ = child.Signal(syscall.SIGCONT)
	time.Sleep(time.Second)
	t.Errorf("stuck after %d events; %d events after another SIGCONT", before, seen.Load()-before)
	_ = child.Signal(syscall.SIGQUIT)
	time.Sleep(time.Second)
	_ = child.Kill()
}
