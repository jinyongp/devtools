package cli

import (
	"context"
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/values"
)

func (a *App) executionDependencies(command execution.Command) (dependencies execution.Dependencies, failure *protocol.Error) {
	defer func() {
		if dirs, e := a.currentPaths(); e == nil {
			dependencies.IsolatedRoot = dirs.IsolatedRoot
		}
	}()
	needsPorts := len(command.Bind)+len(command.Serve) > 0
	if !command.NeedsValues() && !needsPorts {
		return execution.Dependencies{}, nil
	}
	directory, err := a.dataDirectory()
	if err != nil {
		return execution.Dependencies{}, err
	}
	configRoot := ""
	if needsPorts {
		dirs, pathErr := a.currentPaths()
		if pathErr != nil {
			return execution.Dependencies{}, protocol.NewError("io_error", "Cannot resolve user directories.", 1, nil)
		}
		configRoot = dirs.Config
	}
	return (services.Store{Data: filepath.Dir(directory)}).ExecutionDependencies(command, configRoot)
}

func (a *App) prepareExecution(ctx context.Context, command execution.Command, serving ports.ServingPreparation, streams IO) (execution.Prepared, *protocol.Error) {
	dependencies, err := a.executionDependencies(command)
	if err != nil {
		return execution.Prepared{}, err
	}
	dependencies.StdoutTTY = process.OutputTTY(streams.Out)
	dependencies.StderrTTY = process.OutputTTY(streams.Err)
	if directories, e := a.currentPaths(); e == nil {
		dependencies.IsolatedRoot = directories.IsolatedRoot
	}
	dependencies.Serving = serving
	return execution.PrepareInput(ctx, command, dependencies, os.Environ(), execution.PlanOptions{})
}

func (a *App) previewExecution(ctx context.Context, command execution.Command, state *values.State) (execution.Prepared, *protocol.Error) {
	dependencies, err := a.executionDependencies(command)
	if err != nil {
		return execution.Prepared{}, err
	}
	return execution.Preview(ctx, command, state, dependencies)
}

func (a *App) validateProjectCommand(ctx context.Context, p project.Context, name string, envOverride *string) *protocol.Error {
	return a.checkSelectedProjectCommand(ctx, p, name, envOverride, nil, true)
}
func (a *App) preflightProjectCommand(ctx context.Context, p project.Context, name string, envOverride *string) *protocol.Error {
	return a.checkSelectedProjectCommand(ctx, p, name, envOverride, nil, false)
}
func (a *App) checkSelectedProjectCommand(ctx context.Context, p project.Context, name string, envOverride, bundle *string, validate bool) *protocol.Error {
	current, err := a.resolveStoredProject(p.Root, "")
	if err != nil {
		return err
	}
	if current.Root != p.Root || current.Profile != p.Profile {
		return protocol.NewError("instance_conflict", "Project identity changed.", 3, nil)
	}
	if err := execution.DockerModeError(current, []string{name}, current.Root, "system_write", projectUpArgv); err != nil {
		return err
	}
	command, err := execution.ResolveConfigured(current, name, envOverride, nil)
	if err != nil {
		return err
	}
	if bundle != nil {
		command.Selection = *bundle
	}
	dependencies, err := a.executionDependencies(command)
	if err != nil {
		return err
	}
	if validate {
		return execution.Validate(ctx, command, dependencies, os.Environ())
	}
	return execution.Preflight(ctx, command, dependencies, os.Environ())
}
