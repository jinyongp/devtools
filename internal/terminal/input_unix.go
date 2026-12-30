//go:build linux || darwin

package terminal

import (
	"context"
	"io"
	"os"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// ReadLine shows prompt and reads one visible line of at most limit bytes.
// Visible input keeps canonical editing and echo enabled.
func ReadLine(ctx context.Context, in *os.File, out io.Writer, prompt string, limit int) (string, error) {
	fd := int(in.Fd())
	if !InputInForeground(fd) {
		return "", ErrUnavailable
	}
	restore, err := configure(ctx, fd, func(settings *unix.Termios) {
		settings.Lflag |= unix.ECHO | unix.ICANON | unix.ISIG
		settings.Iflag |= unix.ICRNL
	})
	if err != nil {
		return "", ErrUnavailable
	}
	defer restore()
	if _, err := io.WriteString(out, prompt); err != nil {
		return "", ErrWrite
	}
	body := make([]byte, 0, limit)
	tooLong := false
	for {
		next, err := readByte(ctx, fd)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", ErrUnavailable
		}
		if next == '\n' {
			if tooLong {
				return "", ErrTooLong
			}
			return string(body), nil
		}
		if len(body) < limit {
			body = append(body, next)
		} else {
			tooLong = true
		}
	}
}

// ReadSecret shows prompt and reads one line without echo. The caller owns the
// returned bytes and clears them. The process can be in the background.
func ReadSecret(ctx context.Context, in *os.File, out io.Writer, prompt string, limit int) ([]byte, error) {
	fd := int(in.Fd())
	if !term.IsTerminal(fd) {
		return nil, ErrUnavailable
	}
	restore, err := configure(ctx, fd, func(settings *unix.Termios) {
		settings.Lflag &^= unix.ECHO | unix.ECHONL
		settings.Lflag |= unix.ICANON | unix.ISIG
		settings.Iflag |= unix.ICRNL
	})
	if err != nil {
		return nil, err
	}
	defer restore()
	// A visible prompt must mean input can already be sent without being echoed.
	if out != nil {
		if _, err := io.WriteString(out, prompt); err != nil {
			return nil, ErrWrite
		}
		defer func() { _, _ = io.WriteString(out, "\n") }()
	}
	body, err := readSecretLine(ctx, fd, limit)
	if err != nil {
		clear(body)
		return nil, err
	}
	return body, nil
}

func readSecretLine(ctx context.Context, fd, limit int) ([]byte, error) {
	body := make([]byte, 0)
	for {
		next, err := readByte(ctx, fd)
		if err != nil {
			if err == io.EOF && len(body) > 0 {
				return body, nil
			}
			if ctx.Err() != nil {
				return body, ctx.Err()
			}
			return body, ErrRead
		}
		switch next {
		case '\n':
			return body, nil
		case '\r':
		case '\b':
			if len(body) > 0 {
				body = body[:len(body)-1]
			}
		default:
			body = append(body, next)
			if len(body) > limit {
				return body, ErrTooLong
			}
		}
	}
}

// configure applies terminal settings and non-blocking reads. The returned
// function restores both, and drops typed input after a cancellation.
func configure(ctx context.Context, fd int, change func(*unix.Termios)) (func(), error) {
	previous, err := unix.IoctlGetTermios(fd, readSettings)
	if err != nil {
		return nil, &SetupError{"read terminal settings"}
	}
	next := *previous
	change(&next)
	if unix.IoctlSetTermios(fd, writeSettings, &next) != nil {
		return nil, &SetupError{"disable terminal echo"}
	}
	restore := func() {
		setting := uint(writeSettings)
		if ctx.Err() != nil {
			setting = flushSettings
		}
		_ = unix.IoctlSetTermios(fd, setting, previous)
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		restore()
		return nil, &SetupError{"read terminal input flags"}
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags|unix.O_NONBLOCK); err != nil {
		restore()
		return nil, &SetupError{"configure terminal input"}
	}
	return func() {
		_, _ = unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags)
		restore()
	}, nil
}

// readByte polls the terminal directly, so a cancellation leaves no blocked
// reader that could own the terminal or restore stale settings later.
func readByte(ctx context.Context, fd int) (byte, error) {
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	var buffer [1]byte
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		_, err := unix.Poll(poll, 50)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		if poll[0].Revents == 0 {
			continue
		}
		n, err := unix.Read(fd, buffer[:])
		if err == unix.EINTR || err == unix.EAGAIN || err == unix.EWOULDBLOCK {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, io.EOF
		}
		return buffer[0], nil
	}
}
