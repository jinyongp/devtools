//go:build linux || darwin

package terminal

import (
	"context"
	"os"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// escapeWait separates the Esc key from a key sequence that starts with it.
const escapeWait = 100 * time.Millisecond

// Keys reads single keys. Close restores the terminal.
type Keys struct {
	fd      int
	restore func()
}

// OpenKeys turns off echo and line editing. It drops input typed before the
// question, so an earlier Enter cannot answer it.
func OpenKeys(ctx context.Context, in *os.File) (*Keys, error) {
	fd := int(in.Fd())
	if !InputInForeground(fd) {
		return nil, ErrUnavailable
	}
	restore, err := configure(ctx, fd, flushSettings, func(settings *unix.Termios) {
		// Ctrl-C arrives as a key: a stop signal would leave the list on screen.
		settings.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
		settings.Iflag &^= unix.IXON
		settings.Iflag |= unix.ICRNL
		settings.Cc[unix.VMIN], settings.Cc[unix.VTIME] = 1, 0
	})
	if err != nil {
		return nil, ErrUnavailable
	}
	return &Keys{fd: fd, restore: restore}, nil
}

// OpenScreen reports whether out can move its cursor.
func OpenScreen(*os.File) (func(), bool) { return func() {}, true }

func (k *Keys) Close() { k.restore() }

// Next waits for the next key and ignores keys without a meaning here.
func (k *Keys) Next(ctx context.Context) (Key, error) {
	for {
		first, err := readByte(ctx, k.fd)
		if err != nil {
			return Key{}, k.failure(ctx)
		}
		switch first {
		case 3:
			return Key{}, ErrInterrupted
		case '\r', '\n':
			return Key{Code: KeyEnter}, nil
		case '\b', 127:
			return Key{Code: KeyBackspace}, nil
		case 27:
			key, known, err := k.sequence(ctx)
			if err != nil || known {
				return key, err
			}
			continue
		}
		r, err := k.character(ctx, first)
		if err != nil {
			return Key{}, err
		}
		if r != utf8.RuneError && !unicode.IsControl(r) {
			return Key{Code: KeyRune, Rune: r}, nil
		}
	}
}

func (k *Keys) failure(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrUnavailable
}

// sequence reads the rest of a key that starts with Esc.
func (k *Keys) sequence(ctx context.Context) (Key, bool, error) {
	next, waiting, err := pollByte(ctx, k.fd, escapeWait)
	if err != nil {
		return Key{}, false, k.failure(ctx)
	}
	if !waiting || next == 27 {
		return Key{Code: KeyEscape}, true, nil
	}
	if next != '[' && next != 'O' {
		return Key{}, false, nil
	}
	for {
		final, waiting, err := pollByte(ctx, k.fd, escapeWait)
		if err != nil {
			return Key{}, false, k.failure(ctx)
		}
		switch {
		case !waiting:
			return Key{}, false, nil
		case final == 'A':
			return Key{Code: KeyUp}, true, nil
		case final == 'B':
			return Key{Code: KeyDown}, true, nil
		case final >= 0x40 && final <= 0x7e:
			return Key{}, false, nil
		}
	}
}

func (k *Keys) character(ctx context.Context, first byte) (rune, error) {
	body := []byte{first}
	for !utf8.FullRune(body) {
		next, waiting, err := pollByte(ctx, k.fd, escapeWait)
		if err != nil {
			return 0, k.failure(ctx)
		}
		if !waiting {
			break
		}
		body = append(body, next)
	}
	r, _ := utf8.DecodeRune(body)
	return r, nil
}
