package cli

import (
	"context"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/lifecycle"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
)

// withHostRuns treats Compose targets that still have an active host
// execution, started before the command became a Compose target, as host
// commands for the guard. Stopping and observing that execution stays on the
// host, where its record lives; the devtools service could not reach it.
func withHostRuns(ctx context.Context, manager lifecycle.Manager, p project.Context, names []string) (project.Context, *protocol.Error) {
	docker, seen := []string{}, map[string]bool{}
	for _, name := range names {
		if command, ok := p.Commands[name]; ok && command.Docker() && !seen[name] {
			docker, seen[name] = append(docker, name), true
		}
	}
	if len(docker) == 0 {
		return p, nil
	}
	items, e := manager.Status(ctx, p, docker)
	if e != nil || len(items) == 0 {
		return p, e
	}
	commands := make(map[string]project.Command, len(p.Commands))
	for name, command := range p.Commands {
		commands[name] = command
	}
	for _, item := range items {
		command := commands[item.Command]
		command.Compose = nil
		commands[item.Command] = command
	}
	p.Commands = commands
	return p, nil
}

// dockerDirectory names the project root only when --dir selected it, because
// Compose already finds the project upward from the user's working directory.
func dockerDirectory(request Request, root string) string {
	if _, explicit := request.OptionOffsets["dir"]; explicit {
		return root
	}
	return ""
}

// projectUpArgv serves shared preflights that do not know the user's words.
func projectUpArgv(names []string) []string { return append([]string{"project", "up"}, names...) }

// dockerArgv repeats the user's request for the Compose targets only, keeping
// explicit options that also apply inside the devtools service. Options precede
// the names because `run` passes every word after its name to the program,
// which Docker mode does not take.
func dockerArgv(words []string, request Request) func([]string) []string {
	return func(names []string) []string {
		argv := append([]string{}, words...)
		for _, name := range execution.DockerForwardedOptions {
			if _, explicit := request.OptionOffsets[name]; explicit {
				argv = append(argv, "--"+name+"="+request.Options[name])
			}
		}
		return append(argv, names...)
	}
}

// dockerCheckArgv is where a request to diagnose Compose targets goes: the
// check covers all of them.
func dockerCheckArgv([]string) []string { return []string{"docker", "serve", "check"} }
