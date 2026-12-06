//go:build linux || darwin

package process

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestRecoveryBindsSignalsToTheCapturedIncarnation(t *testing.T) {
	command := exec.Command("sleep", "30")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	scope, err := CaptureRecoveryScope(command.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	changedIdentity := scope
	changedIdentity.Members = append([]recoveryMember{}, scope.Members...)
	changedIdentity.Members[0].Identity++
	if _, err := changedIdentity.Recheck(ctx); !errors.Is(err, ErrRecoveryUnverified) {
		t.Fatalf("a different incarnation passed the group check: %v", err)
	}
	if sent, err := signalRecoveryMember(scope, changedIdentity.Members[0], true); err != nil || sent {
		t.Fatalf("signal targeted a different incarnation: %v, %v", sent, err)
	}
	if !scope.OwnsPID(command.Process.Pid) {
		t.Fatal("the fixture did not survive the mismatched signal")
	}
	var saved bool
	changed, err := StopRecoveredGroup(ctx, scope, func(verified RecoveryScope) error {
		saved = verified.OwnsPID(command.Process.Pid)
		return nil
	})
	if err != nil || !changed || !saved {
		t.Fatalf("the owned group was not stopped with durable evidence: %v, %v, %v", changed, saved, err)
	}
	if recovered, err := scope.Recheck(ctx); err != nil || len(recovered.Members) != 0 {
		t.Fatalf("the recovered group still has members: %+v, %v", recovered, err)
	}
}

func TestRecoveryRefreshesSignalIdentityAfterExec(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.Command("/bin/sh", "-c", `IFS= read -r proceed && exec /bin/sh -c 'echo execed; IFS= read -r hold'`)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	scope, err := CaptureRecoveryScope(command.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(input, "continue\n"); err != nil {
		t.Fatal(err)
	}
	announced := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(output).ReadString('\n')
		announced <- line
	}()
	select {
	case line := <-announced:
		if line != "execed\n" {
			t.Fatalf("exec did not reach the fixture: %q", line)
		}
	case <-ctx.Done():
		t.Fatal("exec did not reach the fixture", ctx.Err())
	}
	current, _, err := recoveryIdentity(command.Process.Pid)
	if err != nil || !current.sameProcess(scope.Members[0]) {
		t.Fatalf("exec did not retain the process identity: %+v, %v", current, err)
	}
	if runtime.GOOS == "darwin" {
		if current.Version == scope.Members[0].Version {
			t.Fatal("expected exec to change the Darwin PID version")
		}
		if sent, err := signalRecoveryMember(scope, scope.Members[0], true); err != nil || sent {
			t.Fatalf("signal used the previous PID version: %t, %v", sent, err)
		}
	}
	checked, err := scope.Recheck(ctx)
	if err != nil || len(checked.Members) != 1 || checked.Members[0].Version != current.Version {
		t.Fatalf("recovery did not use the live signal identity: %+v, %v", checked, err)
	}
	changed, err := StopRecoveredGroup(ctx, scope, func(RecoveryScope) error { return nil })
	if err != nil || !changed {
		t.Fatalf("recovery did not stop the exec'ed process: %t, %v", changed, err)
	}
}
