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
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/composeadapter"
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

var (
	serveService   = dockerService{role: dockermode.RoleServe, socket: dockermode.ServeSocket, compose: "devtools"}
	controlService = dockerService{role: dockermode.RoleController, socket: dockermode.ControlSocket, compose: "docker-control"}
	dockerServices = []dockerService{serveService, controlService}
)

// composeProjectPattern is the Compose project name rule.
const composeProjectPattern = `^[a-z0-9][a-z0-9_-]*$`

func dockerConditionSchema() map[string]any {
	return object(map[string]any{
		"code":     stringSchema(),
		"message":  stringSchema(),
		"detected": stringSchema(),
		"next":     map[string]any{"type": "array", "items": stringSchema()},
	}, "code", "message", "next")
}

func dockerStatusSchema() map[string]any {
	return object(map[string]any{
		"role":       map[string]any{"enum": []string{dockermode.RoleServe, dockermode.RoleController}},
		"version":    stringSchema(),
		"commit":     stringSchema(),
		"pid":        map[string]any{"type": "integer", "minimum": 1},
		"started_at": map[string]any{"type": "string", "format": "date-time"},
		"project":    stringSchema(),
		"directory":  stringSchema(),
		"engine":     object(map[string]any{"id": stringSchema(), "api_version": stringSchema(), "version": stringSchema()}, "id", "api_version", "version"),
		"condition":  dockerConditionSchema(),
	}, "role", "version", "commit", "pid", "started_at")
}

func dockerReadinessSchema() map[string]any {
	names := map[string]any{"type": "array", "items": stringSchema()}
	command := object(map[string]any{"name": stringSchema(), "service": stringSchema(), "env": stringSchema(), "bundle": stringSchema(), "vars": names, "secrets": names}, "name", "service", "vars", "secrets")
	return object(map[string]any{
		"project":  stringSchema(),
		"revision": object(map[string]any{"config": stringSchema(), "model": stringSchema()}, "config", "model"),
		"commands": map[string]any{"type": "array", "items": command},
		"serve":    dockerStatusSchema(),
		"control":  dockerStatusSchema(),
	}, "project", "revision", "commands", "serve", "control")
}

func dockerProjectOptions() []Option {
	return []Option{
		{Name: "project", Required: true, MinLength: 1, MaxLength: 128, Pattern: composeProjectPattern, Description: "Compose project this service belongs to; pass ${COMPOSE_PROJECT_NAME}."},
		{Name: "project-directory", Default: dockermode.Workspace, MinLength: 1, Description: "Directory where the checkout is mounted read-only."},
	}
}

func (a *App) registerDocker(version, commit string) {
	base := func(role string, r Request) dockermode.Status {
		return dockermode.Status{Role: role, Version: version, Commit: commit, PID: os.Getpid(), StartedAt: time.Now().UTC().Truncate(time.Second), Project: r.Options["project"], Directory: r.Options["project-directory"]}
	}
	a.commands = append(a.commands,
		Command{Name: "docker serve", Description: "Run the devtools service of a Docker mode project inside the official image until it is stopped.", Options: dockerProjectOptions(), Output: dockerStoppedOutput, Run: func(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
			status := base(serveService.role, r)
			gateway := &dockerGateway{app: a, base: status, log: func(line string) {
				_, _ = fmt.Fprintf(streams.Err, "devtools docker serve: %s\n", line)
			}}
			done := make(chan struct{})
			started := false
			result, e := a.runDockerService(ctx, streams, serveService, status, func(context.Context) dockermode.Status { return status }, gateway.handle, func() {
				started = true
				go func() {
					defer close(done)
					gateway.run(ctx)
				}()
			})
			if started && ctx.Err() != nil {
				<-done
			}
			return result, e
		}},
		Command{Name: "docker serve check", Description: "Report whether Docker mode is ready: the devtools service, the control channel, the engine and the mounted checkout.", Options: []Option{}, Output: func() map[string]any { return itemOutput(dockerReadinessSchema()) }, Run: func(ctx context.Context, _ IO, _ Request) (any, *protocol.Error) {
			return a.dockerServeCheck(ctx)
		}},
		Command{Name: "docker controller", Description: "Run the docker-control service of a Docker mode project inside the official image until it is stopped.", Options: dockerProjectOptions(), Output: dockerStoppedOutput, Run: func(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
			return a.runController(ctx, streams, base(controlService.role, r))
		}},
		Command{Name: "docker controller check", Description: "Report whether the docker-control service is serving and its engine conditions hold.", Options: []Option{}, Output: func() map[string]any { return itemOutput(dockerStatusSchema()) }, Run: func(ctx context.Context, _ IO, _ Request) (any, *protocol.Error) {
			path, e := a.dockerSocket(controlService, false)
			if e != nil {
				return nil, e
			}
			status, err := dockermode.Probe(ctx, path, "")
			if err != nil {
				if refused := dockerRefused(controlService, err); refused != nil {
					return nil, refused
				}
				return nil, dockerUnavailable(controlService, nil)
			}
			if status.Condition != nil {
				return nil, dockerConditionError(*status.Condition, "")
			}
			return map[string]any{"item": status}, nil
		}},
	)
}

func dockerStoppedOutput() map[string]any {
	return object(map[string]any{"item": dockerStatusSchema(), "stopped": map[string]any{"const": true}}, "item", "stopped")
}

// runDockerService serves status on the service socket until ctx ends.
func (a *App) runDockerService(ctx context.Context, streams IO, service dockerService, item dockermode.Status, status func(context.Context) dockermode.Status, handle dockermode.Handler, started func()) (any, *protocol.Error) {
	name := "docker " + service.role
	path, e := a.dockerSocket(service, true)
	if e != nil {
		return nil, e
	}
	err := dockermode.Serve(ctx, path, item.Project, status, handle, func() {
		if started != nil {
			started()
		}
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
	return map[string]any{"item": item, "stopped": true}, nil
}

// runController observes the engine and the checkout on every request, so a
// fixed condition clears on the next check without recreating the service.
// Each observation replaces the status record that the devtools service
// reads when the controller does not answer, and a changed outcome is logged
// as one line for `docker compose logs docker-control`.
func (a *App) runController(ctx context.Context, streams IO, base dockermode.Status) (any, *protocol.Error) {
	path, e := a.dockerSocket(controlService, true)
	if e != nil {
		return nil, e
	}
	dirs, err := a.currentPaths()
	if err != nil {
		return nil, argumentError("Cannot resolve user directories.", "")
	}
	// Creation records live on the controller-state volume, which only this
	// service mounts; the socket directory is shared with the devtools service.
	state := filepath.Join(dirs.Data, "docker-control")
	record := filepath.Join(filepath.Dir(path), filepath.Base(dockermode.ControlRecord))
	client := dockermode.NewEngineClient(a.dockerEngineSocket())
	guide := dockerGuide(base.Project)
	recreate := []string{"docker", "compose", "-p", base.Project, "up", "-d", "--wait", controlService.compose}
	last := ""
	handle, report, watch, leave := a.controlHandler(base, client, state, recreate, func(line string) {
		_, _ = fmt.Fprintf(streams.Err, "devtools docker controller: %s\n", line)
	})
	go watch(ctx)
	write := func(entry dockermode.Record) {
		if err := dockermode.WriteRecord(record, entry); err != nil {
			_, _ = fmt.Fprintf(streams.Err, "devtools docker controller: cannot write %s: %v\n", record, err)
		}
	}
	// measure runs one observation within its own time bound. Only one runs
	// at a time, so the record and the log follow the observation order.
	measure := func() dockermode.Status {
		ctx, cancel := context.WithTimeout(ctx, dockermode.StatusTimeout)
		defer cancel()
		status := base
		engine, condition := dockermode.CheckEngine(ctx, client, recreate)
		if engine.ID != "" {
			status.Engine = &engine
		}
		if condition == nil {
			_, condition = dockermode.ReadProject(ctx, a.composeRunner(), base.Directory, base.Project, guide)
		}
		status.Condition = condition
		write(dockermode.Record{Project: base.Project, PID: base.PID, CheckedAt: time.Now().UTC(), Engine: status.Engine, Condition: condition})
		line := "conditions met"
		if engine.ID != "" && condition == nil {
			line = fmt.Sprintf("conditions met (engine %s, API %s)", engine.ID, engine.APIVersion)
		}
		if condition != nil {
			line = condition.Message + " Next: " + strings.Join(condition.Next, " ")
		}
		if line != last {
			last = line
			_, _ = fmt.Fprintf(streams.Err, "devtools docker controller: %s\n", line)
		}
		if condition == nil {
			report(ctx)
		}
		return status
	}
	// A request waits for an observation that starts after it arrives, so it
	// sees the files as they were when it asked. Requests arriving while one
	// runs share the single observation queued behind it; each observation
	// has its own bound, so waiting never shortens another's time.
	var mu sync.Mutex
	var running, queued *observation
	var run func(*observation)
	run = func(o *observation) {
		o.status = measure()
		close(o.done)
		mu.Lock()
		running, queued = queued, nil
		next := running
		mu.Unlock()
		if next != nil {
			// The requester that started o returns now; the next one runs on.
			go run(next)
		}
	}
	observe := func(context.Context) dockermode.Status {
		mu.Lock()
		var o *observation
		start := false
		switch {
		case running == nil:
			o = &observation{done: make(chan struct{})}
			running, start = o, true
		case queued == nil:
			o = &observation{done: make(chan struct{})}
			queued = o
		default:
			o = queued
		}
		mu.Unlock()
		if start {
			run(o)
		}
		<-o.done
		return o.status
	}
	started := func() {
		// Holding the socket lock, this instance replaces a record left by an
		// earlier one, so a condition fixed by recreating the service is not
		// shown again while the first observation runs. That observation runs
		// beside the accept loop, so the channel answers meanwhile.
		write(dockermode.Record{Project: base.Project, PID: base.PID, CheckedAt: time.Now().UTC()})
		go observe(ctx)
	}
	result, failure := a.runDockerService(ctx, streams, controlService, base, observe, handle, started)
	if ctx.Err() != nil {
		// Within the time Compose waits before it kills the container.
		stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		leave(stopping)
	}
	return result, failure
}

type observation struct {
	done   chan struct{}
	status dockermode.Status
}

// dockerServeCheck follows the readiness order: this service, the control
// channel, the engine conditions it observes, then the mounted checkout,
// which is read again for every check.
func (a *App) dockerServeCheck(ctx context.Context) (any, *protocol.Error) {
	servePath, e := a.dockerSocket(serveService, false)
	if e != nil {
		return nil, e
	}
	serve, err := dockermode.Probe(ctx, servePath, "")
	if err != nil {
		if refused := dockerRefused(serveService, err); refused != nil {
			return nil, refused
		}
		return nil, dockerUnavailable(serveService, nil)
	}
	controlPath, e := a.dockerSocket(controlService, false)
	if e != nil {
		return nil, e
	}
	control, err := dockermode.Probe(ctx, controlPath, serve.Project)
	var refusal *dockermode.Refusal
	if errors.As(err, &refusal) && refusal.Code == "project_mismatch" {
		remedy := dockerLogsRemedy(serve.Project)
		return nil, protocol.NewError("docker_service_refused", "The control channel refused this service: "+refusal.Message, 3, map[string]any{"reason": refusal.Code, "target": map[string]any{"kind": "service", "name": controlService.compose}, "remedies": []protocol.Remedy{remedy}})
	}
	if refused := dockerRefused(controlService, err); refused != nil {
		return nil, refused
	}
	if err != nil {
		// The record explains why the controller stopped answering; it never
		// stands in for a live answer.
		path := filepath.Join(filepath.Dir(controlPath), filepath.Base(dockermode.ControlRecord))
		if last, readErr := dockermode.ReadRecord(path); readErr == nil && last.Project == serve.Project && last.Condition != nil {
			return nil, dockerConditionError(*last.Condition, presentation.LocalTime(last.CheckedAt))
		}
		project := serve.Project
		return nil, dockerUnavailable(controlService, &project)
	}
	if control.Condition != nil {
		return nil, dockerConditionError(*control.Condition, "")
	}
	snapshot, condition := dockermode.ReadProject(ctx, a.composeRunner(), serve.Directory, serve.Project, dockerGuide(serve.Project))
	if condition != nil {
		return nil, dockerConditionError(*condition, "")
	}
	var gateway dockermode.GatewayState
	if err := dockermode.Call(ctx, servePath, dockermode.Request{Op: "gateway"}, &gateway); err != nil {
		return nil, dockerUnavailable(serveService, nil)
	}
	if gateway.Condition != nil {
		return nil, dockerConditionError(*gateway.Condition, "")
	}
	return map[string]any{"item": map[string]any{"project": snapshot.Project, "revision": snapshot.Revision, "commands": snapshot.Commands, "serve": serve, "control": control}}, nil
}

// dockerGuide is the in-container command prefix for guidance. Inside a
// container the project name is known, so guidance names it explicitly.
func dockerGuide(project string) []string {
	return []string{"docker", "compose", "-p", project, "exec", serveService.compose, "dvt"}
}

func dockerLogsRemedy(project string) protocol.Remedy {
	return protocol.Action{Argv: []string{"docker", "compose", "-p", project, "logs", controlService.compose}, Message: "Read the docker-control output for the reason it is not answering.", Effect: "read", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
}

// dockerRefused explains a socket that this user may not use: the socket mode
// stops other users at connect, and the peer check stops root.
func dockerRefused(service dockerService, err error) *protocol.Error {
	var refusal *dockermode.Refusal
	if !(errors.As(err, &refusal) && refusal.Code == "peer_rejected") && !errors.Is(err, os.ErrPermission) {
		return nil
	}
	argv := []string{"docker", "compose", "exec", serveService.compose, "dvt", "docker", "serve", "check"}
	if service == controlService {
		argv = []string{"docker", "compose", "exec", controlService.compose, "devtools", "docker", "controller", "check"}
	}
	remedy := protocol.Action{Argv: argv, Message: "Run the check as the image user, without --user.", Effect: "read", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
	return protocol.NewError("docker_service_refused", "The "+service.compose+" socket accepts only the image user (UID 1000); this command runs as UID "+strconv.Itoa(os.Getuid())+".", 3, map[string]any{"reason": "peer_rejected", "target": map[string]any{"kind": "service", "name": service.compose}, "remedies": []protocol.Remedy{remedy}})
}

func dockerUnavailable(service dockerService, project *string) *protocol.Error {
	argv := []string{"docker", "compose", "logs", service.compose}
	message := "The " + service.compose + " service is not serving."
	if project != nil {
		argv = []string{"docker", "compose", "-p", *project, "logs", service.compose}
		message = "The control channel is not ready: the " + service.compose + " service is not answering and left no failed condition."
	}
	remedy := protocol.Action{Argv: argv, Message: "Read the " + service.compose + " service output for the reason it is not serving.", Effect: "read", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
	code := "docker_service_unavailable"
	if project != nil {
		code = "docker_control_unavailable"
	}
	return protocol.NewError(code, message, 3, map[string]any{"reason": "not_serving", "target": map[string]any{"kind": "service", "name": service.compose}, "remedies": []protocol.Remedy{remedy}})
}

// dockerConditionError reports one broken condition with the command that
// applies its fix. observed is set when the condition comes from the status
// record rather than a live answer.
func dockerConditionError(condition dockermode.Condition, observed string) *protocol.Error {
	effect := "write"
	if len(condition.Next) > 0 && (condition.Next[len(condition.Next)-1] == "check" || contains(condition.Next, "logs") || contains(condition.Next, "config")) {
		effect = "read"
	}
	remedy := protocol.Action{Argv: condition.Next, Message: "Apply the change described above, then run this command.", Effect: effect, Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
	facts := map[string]any{"observed": condition.Detected, "state": "live"}
	message := condition.Message
	if observed != "" {
		// From the status record of a controller that no longer answers.
		facts["state"] = "recorded"
		message += " (recorded " + observed + " by docker-control, which is not answering now)"
	}
	return protocol.NewError("docker_condition_failed", message, 3, map[string]any{"reason": condition.Code, "facts": facts, "target": map[string]any{"kind": "service", "name": controlService.compose}, "remedies": []protocol.Remedy{remedy}})
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func (a *App) composeRunner() composeadapter.Runner {
	if a.dockerCompose != nil {
		return a.dockerCompose
	}
	return dockermode.ComposeCLI
}

func (a *App) dockerEngineSocket() string {
	if a.engineSocket != "" {
		return a.engineSocket
	}
	return dockermode.EngineSocket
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
