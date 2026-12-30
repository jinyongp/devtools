package cli

import (
	"context"
	"errors"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/prompt"
	"github.com/jinyongp/devtools/internal/protocol"
)

// terminalStreams is replaceable so decisions can be tested without a pty.
var terminalStreams = func(streams IO) bool { return prompt.Available(prompt.Streams(streams)) }

// questionConditions describes who may answer a question from this request.
func questionConditions(streams IO, r Request) prompt.Conditions {
	return prompt.Conditions{Terminal: terminalStreams(streams), Text: r.OutputFormat == presentation.FormatText, Agent: r.Agent}
}

func askLine(ctx context.Context, streams IO, question string) (string, *protocol.Error) {
	value, err := prompt.Line(ctx, prompt.Streams(streams), question)
	return value, questionError(err)
}

func askConfirmation(ctx context.Context, streams IO, question string) (bool, *protocol.Error) {
	confirmed, err := prompt.Confirm(ctx, prompt.Streams(streams), question)
	return confirmed, questionError(err)
}

func askChoice(ctx context.Context, streams IO, question prompt.Question) (int, *protocol.Error) {
	index, err := prompt.Select(ctx, prompt.Streams(streams), question)
	return index, questionError(err)
}

func questionError(err error) *protocol.Error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, prompt.ErrCanceled):
		return protocol.ContextError(context.Canceled)
	case errors.Is(err, prompt.ErrTooLong):
		return protocol.NewError("invalid_argument", "The terminal response is too long.", 2, nil)
	case errors.Is(err, prompt.ErrInvalidChoice):
		return protocol.NewError("invalid_argument", "Three invalid choices were entered.", 2, nil)
	case errors.Is(err, prompt.ErrWrite):
		return protocol.NewError("io_error", "Cannot write the terminal prompt.", 1, nil)
	}
	if failure := protocol.ContextError(err); failure != nil {
		return failure
	}
	return protocol.NewError("input_required", "Terminal input is unavailable.", 3, nil)
}

func readTerminalPassphrase(ctx context.Context, streams IO, question string) (string, *protocol.Error) {
	body, err := prompt.Secret(ctx, prompt.Streams(streams), question, transferPassphraseLimit)
	defer clear(body)
	if err != nil {
		return "", passphraseInputError(err)
	}
	return normalizeTransferPassphrase(body)
}

func passphraseInputError(err error) *protocol.Error {
	message := "Cannot read passphrase from terminal."
	var setup *prompt.SetupError
	switch {
	case errors.Is(err, prompt.ErrUnavailable):
		return passphraseRequiredError("import")
	case errors.Is(err, prompt.ErrTooLong):
		return passphraseTooLarge()
	case errors.Is(err, prompt.ErrCanceled), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return protocol.NewError("canceled", "Execution canceled.", 130, nil)
	case errors.Is(err, prompt.ErrWrite):
		message = "Cannot write passphrase prompt."
	case errors.As(err, &setup):
		message = "Cannot " + setup.Operation + "."
	}
	return protocol.NewError("io_error", message, 1, nil)
}
