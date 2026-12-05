//go:build !windows

package privilege

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
)

const (
	hostsHelperTimeout = 2 * time.Minute
	helperStopGrace    = 2 * time.Second
)

func checkRequestSize(kind string, body []byte) *protocol.Error {
	limit := BoundedBodySize
	if kind == "netsetup" {
		limit = 65536
	}
	if len(body) > limit {
		return protocol.NewError("invalid_argument", "Helper input exceeds its bounded request size.", 2, nil)
	}
	return nil
}

func runPlatform(ctx context.Context, kind string, encoded []byte, terminal bool, executable string) *protocol.Error {
	// sudo and the helper own stderr, including terminal authentication.
	defer progress.Suspend(ctx)()
	name, args := executable, []string{"__network-helper", kind}
	if os.Geteuid() != 0 {
		name = "sudo"
		args = []string{"--", executable, "__network-helper", kind}
		if !terminal {
			// JSON stdin belongs to the helper, never to sudo authentication.
			// A cached authorization or a configured policy can permit automation.
			args = append([]string{"-n"}, args...)
		}
	}
	if kind == "hosts" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, hostsHelperTimeout)
		defer cancel()
	}
	command := exec.CommandContext(ctx, name, args...)
	command.Stdin = bytes.NewReader(encoded)
	// The Unix helper has no stdout protocol. Leaving stdout on the null
	// device prevents descendants from keeping a Go copy goroutine alive.
	command.Stderr = os.Stderr
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = helperStopGrace
	err, exited := waitUnixHelper(ctx, command)
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		if condition.Code == "deadline_exceeded" {
			condition.Message = "The OS helper did not finish before the authorization and update deadline."
		}
		if !exited || errors.Is(err, exec.ErrWaitDelay) || killedHelper(err) {
			condition.Details = map[string]any{"effects": "unknown"}
		}
		return condition
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return protocol.NewError("io_error", "The OS helper exited before its input closed.", 3, map[string]any{"effects": "unknown"})
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if exit.ExitCode() == 130 || exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGINT {
				return protocol.ContextError(context.Canceled)
			}
			if kind == "hosts" && exit.ExitCode() == HostsLockTimeoutExitCode {
				return protocol.NewError("hosts_busy", "Timed out waiting for the OS hosts file lock.", 3, nil)
			}
		}
		message := "The OS helper did not complete. Review the administrator authorization and any terminal diagnostics."
		if !terminal {
			message = "The OS helper did not complete. Noninteractive execution requires preauthorized sudo; inspect diagnostics before retrying."
		}
		return protocol.NewError("permission_required", message, 3, nil)
	}
	return nil
}

func killedHelper(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL
}

func waitUnixHelper(ctx context.Context, command *exec.Cmd) (error, bool) {
	if err := command.Start(); err != nil {
		return err, true
	}
	finished := make(chan error, 1)
	go func() { finished <- command.Wait() }()
	select {
	case err := <-finished:
		return err, true
	case <-ctx.Done():
	}
	// Cmd.WaitDelay also needs the OS process to exit. An elevated child may
	// outlive our signals, so bound the caller's wait and report uncertainty.
	timer := time.NewTimer(helperStopGrace + 500*time.Millisecond)
	defer timer.Stop()
	select {
	case err := <-finished:
		return err, true
	case <-timer.C:
		return ctx.Err(), false
	}
}
