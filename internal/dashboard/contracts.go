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
	// records of a profile, named by its storage name: the same ones
	// `project status` shows. An empty name selects the served checkout's.
	Docker func(context.Context, string) (any, *protocol.Error)
	// Guide is the host command prefix that runs this Devtools in Docker
	// mode; empty means the host's own `devtools`.
	Guide string
}
