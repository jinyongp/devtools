//go:build linux || darwin

package terminal

import (
	"errors"
	"io"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func ForegroundProcessGroup(fd int) (int, error) {
	return unix.IoctlGetInt(fd, unix.TIOCGPGRP)
}

// InputInForeground distinguishes a readable terminal from one that will stop
// a background job as soon as it attempts to prompt.
func InputInForeground(fd int) bool {
	group, err := ForegroundProcessGroup(fd)
	return err == nil && group > 0 && group == unix.Getpgrp()
}

// WithSIGTTOUBlocked allows one terminal operation without stopping the
// calling process group. The signal mask only changes on the calling thread.
func WithSIGTTOUBlocked(operation func() error) (failure error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	restore, err := blockSIGTTOU()
	if err != nil {
		return err
	}
	defer func() {
		if err := restore(); err != nil {
			failure = errors.Join(failure, err)
		}
	}()
	return operation()
}

// ForwardedOutput writes the child's filtered bytes from its supervisor,
// which can be in the background while the child owns the terminal.
func ForwardedOutput(file *os.File) io.Writer {
	// Inspect the descriptor without changing a pollable file's blocking mode.
	connection, err := file.SyscallConn()
	if err != nil {
		return file
	}
	isTerminal := false
	if err := connection.Control(func(fd uintptr) {
		isTerminal = term.IsTerminal(int(fd))
	}); err != nil || !isTerminal {
		return file
	}
	return forwardedOutput{file}
}

type forwardedOutput struct {
	file *os.File
}

func (w forwardedOutput) Write(p []byte) (int, error) {
	var written int
	err := WithSIGTTOUBlocked(func() error {
		var writeErr error
		written, writeErr = w.file.Write(p)
		return writeErr
	})
	return written, err
}
