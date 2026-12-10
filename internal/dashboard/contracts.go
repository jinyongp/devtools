package dashboard

import (
	"context"
	"github.com/jinyongp/devtools/internal/protocol"
)

type Contracts struct {
	Build         string
	ResolveAction protocol.ActionResolver
	Collection    func(context.Context, string, string, string, map[string][]string) (map[string]any, *protocol.Error)
	// Docker, set in Docker mode, returns the control service's execution
	// records: the same ones `project status` shows.
	Docker func(context.Context) (any, *protocol.Error)
}
