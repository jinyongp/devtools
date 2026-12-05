//go:build !windows

package cli

import (
	"context"
	"io"
	"os"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/terminal"
	"golang.org/x/sys/unix"
)

// Poll the caller's terminal directly: cancellation leaves no blocked reader.
// Visible input keeps canonical editing and echo enabled.
func readTerminalLine(ctx context.Context, streams IO, prompt string) (string, *protocol.Error) {
	defer progress.Suspend(ctx)()
	failure := func() *protocol.Error {
		return protocol.NewError("input_required", "Terminal input is unavailable.", 3, nil)
	}
	file, ok := streams.In.(*os.File)
	if !ok {
		return "", failure()
	}
	fd := int(file.Fd())
	if !terminal.InputInForeground(fd) {
		return "", failure()
	}
	state, err := unix.IoctlGetTermios(fd, terminalReadState)
	if err != nil {
		return "", failure()
	}
	visible := *state
	visible.Lflag |= unix.ECHO | unix.ICANON | unix.ISIG
	visible.Iflag |= unix.ICRNL
	if unix.IoctlSetTermios(fd, terminalWriteState, &visible) != nil {
		return "", failure()
	}
	defer func() {
		setting := uint(terminalWriteState)
		if ctx.Err() != nil {
			setting = terminalFlushState
		}
		_ = unix.IoctlSetTermios(fd, setting, state)
	}()
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return "", failure()
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags|unix.O_NONBLOCK); err != nil {
		return "", failure()
	}
	defer func() { _, _ = unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags) }()
	if _, err := io.WriteString(streams.Err, prompt); err != nil {
		return "", protocol.NewError("io_error", "Cannot write the terminal prompt.", 1, nil)
	}
	body := make([]byte, 0, maxTerminalResponseLength)
	tooLong := false
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	var buffer [1]byte
	for {
		if failure := protocol.ContextError(ctx.Err()); failure != nil {
			return "", failure
		}
		_, err := unix.Poll(poll, 50)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return "", failure()
		}
		if poll[0].Revents == 0 {
			continue
		}
		n, err := unix.Read(fd, buffer[:])
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil || n == 0 {
			return "", failure()
		}
		if buffer[0] == '\n' {
			if tooLong {
				return "", terminalResponseTooLong()
			}
			return string(body), nil
		}
		if len(body) < maxTerminalResponseLength {
			body = append(body, buffer[0])
		} else {
			tooLong = true
		}
	}
}
