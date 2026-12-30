package cli

import (
	"context"
	"errors"
	"testing"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/prompt"
	"github.com/jinyongp/devtools/internal/protocol"
)

func TestQuestionErrorsKeepPublicCodes(t *testing.T) {
	type result struct {
		code, message string
		exit          int
	}
	check := func(name string, got *protocol.Error, want result) {
		t.Helper()
		if got == nil || got.Code != want.code || got.Message != want.message || got.ExitCode != want.exit {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	if questionError(nil) != nil {
		t.Fatal("an answered question failed")
	}
	canceled := result{"canceled", "Execution canceled.", 130}
	check("line Ctrl-C", questionError(prompt.ErrCanceled), canceled)
	check("line canceled", questionError(context.Canceled), canceled)
	check("line deadline", questionError(context.DeadlineExceeded), result{"deadline_exceeded", "The operation deadline elapsed.", 3})
	check("line too long", questionError(prompt.ErrTooLong), result{"invalid_argument", "The terminal response is too long.", 2})
	check("line write", questionError(prompt.ErrWrite), result{"io_error", "Cannot write the terminal prompt.", 1})
	check("invalid choices", questionError(prompt.ErrInvalidChoice), result{"invalid_argument", "Three invalid choices were entered.", 2})
	check("line unavailable", questionError(prompt.ErrUnavailable), result{"input_required", "Terminal input is unavailable.", 3})

	check("passphrase Ctrl-C", passphraseInputError(prompt.ErrCanceled), canceled)
	check("passphrase canceled", passphraseInputError(context.Canceled), canceled)
	check("passphrase deadline", passphraseInputError(context.DeadlineExceeded), canceled)
	check("passphrase too long", passphraseInputError(prompt.ErrTooLong), result{"invalid_argument", "Passphrase input is too large.", 2})
	check("passphrase write", passphraseInputError(prompt.ErrWrite), result{"io_error", "Cannot write passphrase prompt.", 1})
	check("passphrase setup", passphraseInputError(&prompt.SetupError{Operation: "disable terminal echo"}), result{"io_error", "Cannot disable terminal echo.", 1})
	check("passphrase read", passphraseInputError(errors.New("read failed")), result{"io_error", "Cannot read passphrase from terminal.", 1})
	check("passphrase unavailable", passphraseInputError(prompt.ErrUnavailable), result{"passphrase_required", "Profile transfer passphrase is required.", 3})
}

// Hosts recovery asks a person only. CI gets the reviewed command instead of a
// question that nobody answers.
func TestHostsRecoveryAsksOnlyAPerson(t *testing.T) {
	original := terminalStreams
	t.Cleanup(func() { terminalStreams = original })
	terminalStreams = func(IO) bool { return true }
	for _, row := range []struct {
		name string
		ci   string
		r    Request
		want bool
	}{
		{"person", "", Request{OutputFormat: presentation.FormatText}, true},
		{"CI", "true", Request{OutputFormat: presentation.FormatText}, false},
		{"agent", "", Request{OutputFormat: presentation.FormatText, Agent: true}, false},
		{"JSON", "", Request{OutputFormat: presentation.FormatJSON}, false},
	} {
		t.Setenv("CI", row.ci)
		if got := canReviewHosts(IO{}, row.r); got != row.want {
			t.Errorf("%s: canReviewHosts = %v, want %v", row.name, got, row.want)
		}
	}
}
