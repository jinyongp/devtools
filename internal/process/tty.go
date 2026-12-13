//go:build linux || darwin

package process

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/jinyongp/devtools/internal/terminal"
)

type ttySession struct {
	fd         int
	parentPgrp int
	shellPgrp  int
	pause      func(context.Context)
	clientLost <-chan struct{}
}

type foregroundTTYKey struct{}

// ShellProcessGroup is captured by the terminal client before spawning its
// owner. The owner's immediate parent is the client, not the interactive shell.
func ShellProcessGroup() int {
	if ppid := os.Getppid(); ppid > 0 {
		if group, err := syscall.Getpgid(ppid); err == nil && group > 0 {
			return group
		}
	}
	return syscall.Getpgrp()
}

func detectTTY(in io.Reader) *ttySession {
	input, ok := in.(*os.File)
	if !ok {
		return nil
	}
	fd := int(input.Fd())
	foreground, err := terminal.ForegroundProcessGroup(fd)
	if err != nil {
		return nil
	}
	parent := syscall.Getpgrp()
	if parent <= 0 || foreground != parent {
		return nil
	}
	return &ttySession{fd: fd, parentPgrp: parent, shellPgrp: ShellProcessGroup()}
}

// OwnForegroundJob leaves the shell's job group after interactive preparation.
// The owner can now clean up even when the terminal client has been suspended.
// The returned function rejoins the client's group for final CLI output.
func OwnForegroundJob(ctx context.Context, in io.Reader, shellGroup int, pause func(context.Context), clientLost <-chan struct{}) (context.Context, func(), error) {
	tty := detectTTY(in)
	jobGroup := syscall.Getpgrp()
	if err := syscall.Setpgid(0, 0); err != nil {
		return ctx, nil, err
	}
	if tty != nil {
		tty.shellPgrp, tty.pause, tty.clientLost = shellGroup, pause, clientLost
		ctx = context.WithValue(ctx, foregroundTTYKey{}, tty)
	}
	leave := func() {
		// The group may already be gone if the terminal client exited.
		_ = syscall.Setpgid(0, jobGroup)
	}
	return ctx, leave, nil
}

func executionTTY(ctx context.Context, in io.Reader) *ttySession {
	if tty, ok := ctx.Value(foregroundTTYKey{}).(*ttySession); ok {
		if file, ok := in.(*os.File); ok && int(file.Fd()) == tty.fd {
			return tty
		}
	}
	return detectTTY(in)
}

func (t *ttySession) childAttrs() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Foreground: true, Ctty: t.fd}
}

func (t *ttySession) restoreIfOwned(childPgrp int) error {
	if !t.clientAvailable() {
		return nil
	}
	foreground, err := terminal.ForegroundProcessGroup(t.fd)
	if err != nil {
		return err
	}
	if foreground != childPgrp {
		return nil
	}
	return ttySetForegroundPgrp(t.fd, t.parentPgrp)
}

func (t *ttySession) restoreAfterStartFailure() error {
	if !t.clientAvailable() {
		return nil
	}
	foreground, err := terminal.ForegroundProcessGroup(t.fd)
	if err != nil {
		return err
	}
	if foreground == t.parentPgrp {
		return nil
	}
	return ttySetForegroundPgrp(t.fd, t.parentPgrp)
}

func (t *ttySession) continueChild(childPgrp int) error {
	foreground, err := ttyResumeForegroundPgrp(t.fd, t.parentPgrp, t.shellPgrp)
	if err != nil {
		return err
	}
	if foreground == t.parentPgrp {
		if err := ttySetForegroundPgrp(t.fd, childPgrp); err != nil {
			return err
		}
	}
	if err := syscall.Kill(-childPgrp, syscall.SIGCONT); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func (t *ttySession) handleStop(ctx context.Context, childPgrp int) error {
	if err := t.restoreIfOwned(childPgrp); err != nil {
		return err
	}
	if t.pause != nil {
		t.pause(ctx)
	} else if err := PauseForegroundJob(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	return t.continueChild(childPgrp)
}

func (t *ttySession) clientAvailable() bool {
	select {
	case <-t.clientLost:
		return false
	default:
		return true
	}
}

// PauseForegroundJob is called in the terminal client. Only that client can
// suspend its own job without suspending the owner that must still serve stop.
// It returns after the job has been continued. kill alone can return while
// another thread has yet to stop the process, and resuming the service then
// makes it read a terminal the shell still owns.
func PauseForegroundJob() error {
	continued := make(chan os.Signal, 1)
	signal.Notify(continued, syscall.SIGCONT)
	defer signal.Stop(continued)
	// Stop the wrapper job group when this process is its leader so pipeline
	// peers stop with it. If the caller shares a non-job-control parent pgrp,
	// stop only this process to avoid suspending the parent shell.
	target := os.Getpid()
	if syscall.Getpgrp() == target {
		target = 0
	}
	if err := syscall.Kill(target, syscall.SIGSTOP); err != nil {
		return err
	}
	// The kernel ignores a stop an init process sends itself, as when devtools
	// is a container's entry point, so no continue will ever follow.
	if os.Getpid() == 1 {
		return nil
	}
	<-continued
	return nil
}
