// Package prompt asks a person one question on the terminal. Commands supply
// the wording and turn the returned errors into their own public errors.
package prompt

import (
	"context"
	"io"
	"os"
	"strings"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/terminal"
	"golang.org/x/term"
)

// maxLineLength fits every accepted answer plus one character, so a name that
// is one character too long still reaches the command's own validation.
const maxLineLength = 129

// A canceled context returns its own error instead of ErrCanceled.
var (
	// ErrUnavailable means that nobody can answer on this input.
	ErrUnavailable = terminal.ErrUnavailable
	// ErrCanceled means that the person stopped the question with Ctrl-C.
	ErrCanceled = terminal.ErrInterrupted
	// ErrTooLong means that the answer exceeds the accepted length.
	ErrTooLong = terminal.ErrTooLong
	// ErrWrite means that the question could not be shown.
	ErrWrite = terminal.ErrWrite
)

// SetupError means that the terminal could not be prepared for a secret.
type SetupError = terminal.SetupError

// Streams are the input and outputs of the command that asks.
type Streams struct {
	In  io.Reader
	Out io.Writer
	Err io.Writer
}

// Conditions describe who is likely to see a question.
type Conditions struct {
	Terminal bool // every stream is a terminal that this process may use
	Text     bool // the command answers in text, not JSON
	Agent    bool
	Forced   bool // --interactive
	Disabled bool // --no-interactive
}

// Allowed decides whether to ask. A question needs a terminal and text output.
// Agents and CI are not asked unless the caller chose --interactive.
func Allowed(c Conditions) bool {
	if c.Disabled || !c.Terminal || !c.Text {
		return false
	}
	return c.Forced || !c.Agent && !InCI()
}

// InCI reports whether the environment declares an automated run.
func InCI() bool {
	ci := strings.ToLower(os.Getenv("CI"))
	return ci == "1" || ci == "true"
}

// Available reports whether input and both outputs are terminals and this
// process may read the input now.
func Available(s Streams) bool {
	if in, ok := s.In.(*os.File); !ok || !terminal.CanRead(in) {
		return false
	}
	for _, stream := range []io.Writer{s.Out, s.Err} {
		file, ok := stream.(*os.File)
		if !ok || !term.IsTerminal(int(file.Fd())) {
			return false
		}
	}
	return true
}

// Line shows question and reads one visible answer without its line ending.
func Line(ctx context.Context, s Streams, question string) (string, error) {
	defer progress.Suspend(ctx)()
	in, ok := s.In.(*os.File)
	if !ok {
		return "", ErrUnavailable
	}
	return terminal.ReadLine(ctx, in, s.Err, question, maxLineLength)
}

// Confirm asks a yes or no question. Every answer other than y or yes is no.
func Confirm(ctx context.Context, s Streams, question string) (bool, error) {
	answer, err := Line(ctx, s, question+" [y/N] ")
	if err != nil {
		return false, err
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes", nil
}

// Secret shows question and reads one answer of at most limit bytes without
// echo. It only needs a terminal input. The caller clears the returned bytes.
func Secret(ctx context.Context, s Streams, question string, limit int) ([]byte, error) {
	defer progress.Suspend(ctx)()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	in, ok := s.In.(*os.File)
	if !ok {
		return nil, ErrUnavailable
	}
	return terminal.ReadSecret(ctx, in, s.Err, question, limit)
}
