package prompt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/terminal"
	"golang.org/x/term"
)

// ErrInvalidChoice means that three answers named no listed choice.
var ErrInvalidChoice = errors.New("three invalid choices were entered")

const (
	cancelLabel    = "Cancel"
	choiceAttempts = 3
	minimumHeight  = 5 // label, one row, "No matches.", hint and a spare line
)

// Choice is one answer. A pinned choice stays listed under every filter.
type Choice = cliui.Choice

// Question asks for one of several choices.
type Question struct {
	Notice  string // full lines shown above the list; they stay on screen
	Label   string
	Choices []Choice
	Cancel  bool // list Cancel last and start on it
}

// Select returns the index of the chosen answer. The person moves with the
// arrow keys and types to filter. A terminal that cannot move its cursor lists
// the same choices by number.
func Select(ctx context.Context, s Streams, q Question) (int, error) {
	defer progress.Suspend(ctx)()
	in, ok := s.In.(*os.File)
	out, visible := s.Err.(*os.File)
	if !ok || !visible || !terminal.CanRead(in) {
		return 0, ErrUnavailable
	}
	if _, height, err := term.GetSize(int(out.Fd())); movesCursor() && (err != nil || height <= 0 || height >= minimumHeight) {
		if restore, ok := terminal.OpenScreen(out); ok {
			defer restore()
			return selectByKey(ctx, in, out, q)
		}
	}
	return selectByNumber(ctx, s, q)
}

// movesCursor follows TERM. Windows consoles do not set it.
func movesCursor() bool {
	name := os.Getenv("TERM")
	return name != "dumb" && (name != "" || runtime.GOOS == "windows")
}

func selectByKey(ctx context.Context, in, out *os.File, q Question) (_ int, result error) {
	keys, err := terminal.OpenKeys(ctx, in)
	if err != nil {
		return 0, err
	}
	defer keys.Close()
	choices, initial := q.Choices, 0
	if q.Cancel {
		choices = append(append([]Choice(nil), choices...), Choice{Label: cancelLabel, Pinned: true})
		initial = len(choices) - 1
	}
	list := cliui.NewSelection(q.Label, choices, initial)
	answer := ""
	defer func() {
		width, _, _ := term.GetSize(int(out.Fd()))
		if _, err := io.WriteString(out, list.Close(answer, width)); err != nil && result == nil {
			result = ErrWrite
		}
	}()
	if _, err := io.WriteString(out, q.Notice); err != nil {
		return 0, ErrWrite
	}
	for {
		width, height, _ := term.GetSize(int(out.Fd()))
		if _, err := io.WriteString(out, list.Frame(width, height)); err != nil {
			return 0, ErrWrite
		}
		key, err := keys.Next(ctx)
		if err != nil {
			return 0, err
		}
		switch key.Code {
		case terminal.KeyUp:
			list.Move(-1)
		case terminal.KeyDown:
			list.Move(1)
		case terminal.KeyBackspace:
			list.Erase()
		case terminal.KeyRune:
			list.Type(key.Rune)
		case terminal.KeyEscape:
			return 0, ErrCanceled
		case terminal.KeyEnter:
			index, ok := list.Current()
			if !ok {
				continue
			}
			if index == len(q.Choices) {
				return 0, ErrCanceled
			}
			answer = q.Choices[index].Label
			return index, nil
		}
	}
}

func selectByNumber(ctx context.Context, s Streams, q Question) (int, error) {
	var text strings.Builder
	text.WriteString(q.Notice)
	text.WriteString(cliui.Escape(q.Label) + ":\n")
	cancel := len(q.Choices) + 1
	for i, choice := range q.Choices {
		fmt.Fprintf(&text, "%d) %s\n", i+1, cliui.Escape(choice.Label))
	}
	fmt.Fprintf(&text, "%d) %s\nChoice [%d]: ", cancel, cancelLabel, cancel)
	for range choiceAttempts {
		answer, err := Line(ctx, s, text.String())
		if err != nil {
			return 0, err
		}
		answer = strings.TrimSpace(answer)
		number, err := strconv.Atoi(answer)
		switch {
		case answer == "" || err == nil && number == cancel:
			return 0, ErrCanceled
		case err == nil && number >= 1 && number < cancel:
			return number - 1, nil
		}
	}
	return 0, ErrInvalidChoice
}
