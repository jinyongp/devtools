package process

import (
	"context"
	"io"

	"github.com/jinyongp/devtools/internal/protocol"
)

// ExecuteWithInputs runs a command that reads each input once from a path of
// its own, as `cat path` would. The data moves through pipes, so it reaches
// neither the arguments, the environment nor a file.
func ExecuteWithInputs(ctx context.Context, inputs [][]byte, args func(paths []string) []string, dir string, env []string, out, diagnostic io.Writer) (int, *protocol.Error) {
	served, attached, err := serveInputs(ctx, inputs)
	if err != nil {
		return 0, protocol.NewError("io_error", "Cannot prepare private command input.", 1, nil)
	}
	// An input that the command left unread ends together with the command.
	defer served.close()
	return ExecuteOwned(attached, args(served.paths), dir, env, nil, out, diagnostic, nil)
}
