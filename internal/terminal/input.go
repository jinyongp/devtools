package terminal

import (
	"errors"
	"os"

	"golang.org/x/term"
)

var (
	// ErrUnavailable means that the stream cannot take typed input.
	ErrUnavailable = errors.New("terminal input is unavailable")
	// ErrInterrupted means that Ctrl-C was read as input, not as a signal.
	ErrInterrupted = errors.New("terminal input was interrupted")
	// ErrTooLong means that the typed line exceeds the caller's limit.
	ErrTooLong = errors.New("terminal input is too long")
	// ErrWrite means that the prompt could not be written.
	ErrWrite = errors.New("terminal prompt could not be written")
	// ErrRead means that reading failed or ended before a complete line.
	ErrRead = errors.New("terminal input could not be read")
)

// SetupError means that the terminal could not be prepared for input.
type SetupError struct{ Operation string }

func (e *SetupError) Error() string { return "cannot " + e.Operation }

// CanRead reports whether file is a terminal that this process may read now.
func CanRead(file *os.File) bool {
	fd := int(file.Fd())
	return term.IsTerminal(fd) && InputInForeground(fd)
}
