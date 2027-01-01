//go:build linux || darwin

package terminal

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// SizeOf reads the size of a terminal.
func SizeOf(file *os.File) (Size, error) {
	size, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return Size{}, err
	}
	return Size{Rows: size.Row, Columns: size.Col, Width: size.Xpixel, Height: size.Ypixel}, nil
}

// Resize changes the size of a terminal. Programs in it are told. macOS refuses
// it to a process in the background of the terminal unless SIGTTOU is blocked.
func Resize(file *os.File, size Size) error {
	return WithSIGTTOUBlocked(func() error {
		return unix.IoctlSetWinsize(int(file.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: size.Rows, Col: size.Columns, Xpixel: size.Width, Ypixel: size.Height})
	})
}

// NewTerminal creates a terminal for programs. What they write is read from the
// other end, and what is written there is typed input for them.
func NewTerminal() (file, other *os.File, err error) {
	other, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	name, err := terminalName(other)
	if err == nil {
		file, err = os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	}
	if err != nil {
		_ = other.Close()
		return nil, nil, err
	}
	return file, other, nil
}

// TakeTerminal makes the terminal the one of this process, which must have just
// started a session.
func TakeTerminal(file *os.File) error {
	return unix.IoctlSetInt(int(file.Fd()), unix.TIOCSCTTY, 0)
}
