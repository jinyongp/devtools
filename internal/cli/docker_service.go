package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/jinyongp/devtools/internal/dockermode"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/protocol"
)

// dockerService describes one long-lived service of a Docker mode project:
// the devtools service runs `docker serve`, the docker-control service runs
// `docker controller`. Each answers on its own socket while it runs.
type dockerService struct {
	role, socket, compose string
}

var dockerServices = []dockerService{
	{role: dockermode.RoleServe, socket: dockermode.ServeSocket, compose: "devtools"},
	{role: dockermode.RoleController, socket: dockermode.ControlSocket, compose: "docker-control"},
}

func dockerStatusSchema() map[string]any {
	return object(map[string]any{
		"role":       map[string]any{"enum": []string{dockermode.RoleServe, dockermode.RoleController}},
		"version":    stringSchema(),
		"commit":     stringSchema(),
		"pid":        map[string]any{"type": "integer", "minimum": 1},
		"started_at": map[string]any{"type": "string", "format": "date-time"},
	}, "role", "version", "commit", "pid", "started_at")
}

func (a *App) registerDocker(version, commit string) {
	for _, service := range dockerServices {
		service := service
		name := "docker " + service.role
		if service.role == dockermode.RoleController {
			name = "docker controller"
		}
		a.commands = append(a.commands,
			Command{Name: name, Description: fmt.Sprintf("Run the %s service of a Docker mode project inside the official image until it is stopped.", service.compose), Options: []Option{}, Output: object(map[string]any{"item": dockerStatusSchema(), "stopped": map[string]any{"const": true}}, "item", "stopped"), Run: func(ctx context.Context, streams IO, _ Request) (any, *protocol.Error) {
				path, e := a.dockerSocket(service, true)
				if e != nil {
					return nil, e
				}
				status := dockermode.Status{Role: service.role, Version: version, Commit: commit, PID: os.Getpid(), StartedAt: time.Now().UTC().Truncate(time.Second)}
				err := dockermode.Serve(ctx, path, status, func() {
					// Compose shows this line in `docker compose logs`.
					_, _ = fmt.Fprintf(streams.Err, "devtools %s: ready\n", name)
				})
				if errors.Is(err, dockermode.ErrAlreadyServing) {
					// SameStoreAction lets output binding keep this invocation's
					// isolated root, which decides the socket the check reads.
					remedy := protocol.Remedy{Relation: protocol.SameStoreAction, Argv: []string{"devtools", "docker", service.role, "check"}, RequiredInputs: []string{}, Message: "Inspect the " + name + " process that is already serving.", Effect: "read"}
					return nil, protocol.NewError("docker_service_running", "Another "+name+" process already serves this container.", 3, map[string]any{"reason": "already_serving", "remedies": []protocol.Remedy{remedy}})
				}
				if err != nil {
					return nil, protocol.NewError("docker_service_failed", name+" could not open its socket: "+err.Error(), 1, map[string]any{"reason": "socket_failed"})
				}
				return map[string]any{"item": status, "stopped": true}, nil
			}},
			Command{Name: name + " check", Description: fmt.Sprintf("Report whether the %s service is serving.", service.compose), Options: []Option{}, Output: itemOutput(dockerStatusSchema()), Run: func(ctx context.Context, _ IO, _ Request) (any, *protocol.Error) {
				path, e := a.dockerSocket(service, false)
				if e != nil {
					return nil, e
				}
				status, err := dockermode.Probe(ctx, path)
				if err != nil {
					remedy := protocol.Action{Argv: []string{"docker", "compose", "logs", service.compose}, Message: "Read the " + service.compose + " service output for the reason it is not serving.", Effect: "read", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
					return nil, protocol.NewError("docker_service_unavailable", "The "+service.compose+" service is not serving.", 3, map[string]any{"reason": "not_serving", "target": map[string]any{"kind": "service", "name": service.compose}, "remedies": []protocol.Remedy{remedy}})
				}
				return map[string]any{"item": status}, nil
			}},
		)
	}
}

// dockerSocket keeps the image's fixed paths, except under an isolated root
// where tests and isolated runs must not touch /run. Only the serving command
// creates the directory; a check reads without effects.
func (a *App) dockerSocket(service dockerService, create bool) (string, *protocol.Error) {
	dirs, err := a.currentPaths()
	if err != nil {
		return "", argumentError("Cannot resolve user directories.", "")
	}
	if dirs.IsolatedRoot == "" {
		return service.socket, nil
	}
	directory := filepath.Join(dirs.Runtime, "docker")
	// Unix socket paths are limited to about 104 bytes (macOS); a long
	// isolated root gets a private short directory derived from it instead.
	if len(filepath.Join(directory, service.role+".sock.lock")) >= 100 {
		sum := sha256.Sum256([]byte(filepath.Clean(directory)))
		temporary := "/tmp"
		if canonical, err := filepath.EvalSymlinks(temporary); err == nil {
			temporary = canonical
		}
		directory = filepath.Join(temporary, "devtools-docker-"+strconv.Itoa(os.Getuid())+"-"+hex.EncodeToString(sum[:8]))
	}
	// Serving creates the private directory; checking only validates one that
	// exists, so a directory another user planted in /tmp is never trusted.
	if _, statErr := os.Lstat(directory); create || statErr == nil {
		root, err := platformfs.OpenRoot(directory, create)
		if err != nil {
			return "", protocol.NewError("docker_service_failed", "The socket directory "+directory+" is not a private directory of this user.", 1, map[string]any{"reason": "socket_failed"})
		}
		_ = root.Close()
	}
	return filepath.Join(directory, service.role+".sock"), nil
}
