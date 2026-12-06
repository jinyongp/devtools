//go:build linux || darwin

package process

import (
	"context"
	"errors"
	"os/exec"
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
