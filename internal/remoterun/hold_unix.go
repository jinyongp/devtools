//go:build !windows

package remoterun

import (
	"context"
	"os"
	"sync"
	"syscall"

	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/terminal"
	"golang.org/x/sys/unix"
)

type terminalSize = terminal.Size

// leadSession makes sure that this process can have its own terminal, also when
// the login shell did not start it in its place.
func leadSession() error {
	if session, err := unix.Getsid(0); err != nil || session == os.Getpid() {
		return err
	}
	_, err := syscall.Setsid()
	return err
}

// endSession ends a login shell and what it started.
func endSession(shell *os.Process) { _ = syscall.Kill(-shell.Pid, syscall.SIGKILL) }

// openStreams creates the streams of the command. Those that are a terminal on
// the other side share one, which becomes the terminal of this process.
func openStreams(s start) (e *ends, err error) {
	syscall.Umask(s.Umask)
	e = &ends{}
	opened := []*os.File{}
	defer func() {
		if err != nil {
			for _, file := range opened {
				_ = file.Close()
			}
		}
	}()
	if s.Input || s.Output || s.Errors {
		file, other, err := terminal.NewTerminal()
		if err != nil {
			return nil, err
		}
		opened = append(opened, file, other)
		if err := terminal.TakeTerminal(file); err != nil {
			return nil, err
		}
		if err := terminal.SetModes(file, s.Modes); err != nil {
			return nil, err
		}
		e.resize = func(size terminalSize) { _ = terminal.Resize(other, size) }
		e.outputs = append(e.outputs, source{toTerminal, other})
		if s.Input {
			e.in, e.input, e.terminal = file, other, true
		}
		if s.Output {
			e.out = file
		}
		if s.Errors {
			e.errors = file
		}
	}
	if e.in == nil {
		read, write, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		opened = append(opened, read, write)
		e.in, e.input, e.endInput = read, write, sync.OnceFunc(func() { _ = write.Close() })
	}
	for _, place := range []struct {
		file **os.File
		to   uint8
	}{{&e.out, toOutput}, {&e.errors, toErrors}} {
		if *place.file != nil {
			continue
		}
		if place.to == toErrors && s.Joined {
			e.errors = e.out
			continue
		}
		read, write, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		opened = append(opened, read, write)
		*place.file = write
		e.outputs = append(e.outputs, source{place.to, read})
	}
	return e, nil
}

// own gives the command the terminal of this process.
func (h *holder) own(ctx context.Context, e *ends) context.Context {
	if !e.terminal {
		return ctx
	}
	return process.OwnTerminal(ctx, e.in, h.pause)
}
