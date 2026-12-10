package execution

import (
	"strings"

	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
)

// DockerGuidance describes the Compose targets among names and the one
// command that runs them in the official image's devtools service. The
// installed binary never operates the Docker Engine. argv receives only the
// Compose targets and returns the devtools words to run inside that service.
// Omitting -p lets Compose resolve the project as it did for `docker compose
// up`: it searches upward from the working directory. A nonempty directory
// names a project selected elsewhere. effect is the request's own effect.
type DockerGuidance struct {
	Docker  []string
	Host    []string
	Message string
	Remedy  protocol.Remedy
}

func DockerModeGuidance(p project.Context, names []string, directory, effect string, argv func(docker []string) []string) (DockerGuidance, bool) {
	var g DockerGuidance
	for _, name := range names {
		if command, ok := p.Commands[name]; ok && command.Docker() {
			g.Docker = append(g.Docker, name)
		} else {
			g.Host = append(g.Host, name)
		}
	}
	if len(g.Docker) == 0 {
		return g, false
	}
	g.Message = strings.Join(g.Docker, ", ") + " runs as a Compose service; run it in the project's devtools service."
	if len(g.Docker) > 1 {
		g.Message = strings.Join(g.Docker, ", ") + " run as Compose services; run them in the project's devtools service."
	}
	compose := []string{"docker", "compose"}
	if directory != "" {
		compose = append(compose, "--project-directory", directory)
	}
	g.Remedy = protocol.Action{
		Argv:     append(append(compose, "exec", "devtools", "dvt"), argv(g.Docker)...),
		Message:  "Run the Compose target in the project's devtools service.",
		Effect:   effect,
		Relation: protocol.ManualAction,
	}.Remedy(protocol.InvocationContext{})
	return g, true
}

// DockerModeError refuses Compose targets before any effect.
func DockerModeError(p project.Context, names []string, directory, effect string, argv func(docker []string) []string) *protocol.Error {
	g, ok := DockerModeGuidance(p, names, directory, effect, argv)
	if !ok {
		return nil
	}
	message := g.Message
	if len(g.Host) > 0 {
		message += " Run " + strings.Join(g.Host, ", ") + " on the host separately."
	}
	target := map[string]any{"kind": "command", "name": g.Docker[0]}
	return protocol.NewError("docker_mode_required", message, 3, map[string]any{"reason": "docker_mode", "target": target, "remedies": []protocol.Remedy{g.Remedy}})
}

// ResolveHostExecution resolves a command the host is about to run. Paths that
// re-resolve stored executions (managed restarts, value-triggered restarts,
// network snapshots) reach it after the command may have become a Compose
// target, so they refuse it here rather than launching its exec on the host.
func ResolveHostExecution(p project.Context, name string, envOverride *string, extraArgs []string) (Command, *protocol.Error) {
	if e := DockerModeError(p, []string{name}, p.Root, "system_write", func(names []string) []string { return append([]string{"project", "up"}, names...) }); e != nil {
		return Command{}, e
	}
	return ResolveConfigured(p, name, envOverride, extraArgs)
}

// DockerForwardedOptions carry the user's explicit choices into the container.
// Host-only inputs (profile override, directory, isolated root, request ID and
// host proxy preparation) are omitted because they do not apply there.
var DockerForwardedOptions = []string{"env", "bundle", "output", "stdout", "stderr", "timeout", "capture-logs"}
