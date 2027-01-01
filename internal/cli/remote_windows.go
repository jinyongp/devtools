package cli

import (
	"context"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/protocol"
)

// runElsewhere only refuses a place that the user asked for. devtools for
// Windows runs commands here.
func (a *App) runElsewhere(_ context.Context, _ IO, request Request, command execution.Command, _ bool) (processResult, *protocol.Error, bool) {
	_, failure := a.runPlaces(command, request)
	return processResult{}, failure, failure != nil
}

func (a *App) checkRemote(_ context.Context, _ IO, request Request) (any, *protocol.Error) {
	return nil, a.noRemoteRuns(request)
}

func (a *App) attachRemote(_ context.Context, _ IO, request Request) (any, *protocol.Error) {
	return nil, a.noRemoteRuns(request)
}

func (a *App) stopRemote(_ context.Context, _ IO, request Request) (any, *protocol.Error) {
	return nil, a.noRemoteRuns(request)
}

func (a *App) noRemoteRuns(request Request) *protocol.Error {
	p, failure := a.resolveStoredProject(request.Options["dir"], "")
	if failure != nil {
		return failure
	}
	return unsupportedPlatform(execution.Command{Project: p}, "")
}

func (a *App) remoteRunNames(completionQuery, string) []string { return nil }

// RunRemoteProbe has nothing to do here.
func RunRemoteProbe(context.Context, string, string, []string) {}
