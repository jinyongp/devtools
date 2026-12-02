//go:build !linux && !darwin

package cli

import (
	"context"
	"io"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/protocol"
)

func (a *App) RunNative(ctx context.Context, args []string, streams IO) int {
	return a.Run(ctx, args, streams)
}

func forwardForegroundService(context.Context, IO, execution.Command) (processResult, *protocol.Error, bool) {
	return processResult{}, nil, false
}

func enterForegroundOwner(ctx context.Context, _ io.Reader) (context.Context, func(), *protocol.Error) {
	return ctx, nil, nil
}
