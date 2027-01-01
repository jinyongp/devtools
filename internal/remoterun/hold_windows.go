package remoterun

import (
	"context"
	"errors"
	"os"

	"github.com/jinyongp/devtools/internal/terminal"
)

type terminalSize = terminal.Size

func leadSession() error { return errors.ErrUnsupported }

func endSession(shell *os.Process) { _ = shell.Kill() }

func openStreams(start) (*ends, error) { return nil, errors.ErrUnsupported }

func (h *holder) own(ctx context.Context, _ *ends) context.Context { return ctx }
