package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/composeadapter"
	"github.com/jinyongp/devtools/internal/dockerctl"
	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockermode"
	"github.com/jinyongp/devtools/internal/dockerspec"
	"github.com/jinyongp/devtools/internal/lifecycle"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/projectfile"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
	"github.com/jinyongp/devtools/internal/values"
)

// dockerModeEnv is set by the official image. Inside it, project lifecycle
// commands and `run` for Compose targets go to the control service, which
// holds the engine socket.
const dockerModeEnv = "DEVTOOLS_DOCKER_MODE"

func dockerMode() bool { return os.Getenv(dockerModeEnv) == "1" }

// dockerTargets splits names into Compose targets and refuses the rest:
// inside the image only Compose targets run, host commands stay with the
// devtools installed on the host.
func dockerTargets(p project.Context, names []string, words []string) ([]string, *protocol.Error) {
	var host []string
	for _, name := range names {
		command, ok := p.Commands[name]
		if !ok {
			return nil, protocol.NewError("command_not_found", "devtools.toml has no command "+name+".", 3, map[string]any{"command": name})
		}
		if !command.Docker() {
			host = append(host, name)
		}
	}
	if len(host) > 0 {
		argv := append(append([]string{"devtools"}, words...), host...)
		remedy := protocol.Action{Argv: argv, Message: "Run it on the host, outside the devtools service.", Effect: "system_write", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
		return nil, protocol.NewError("host_command_in_docker_mode", strings.Join(host, ", ")+" is not a Compose target; the devtools service runs only Compose targets.", 3, map[string]any{"reason": "host_command", "commands": host, "remedies": []protocol.Remedy{remedy}})
	}
	return names, nil
}

// callControl sends one operation and turns its refusal or failure into the
// same errors `docker serve check` reports. prepare, when set, completes the
// request once the Compose project is known, before anything is sent.
func (a *App) callControl(ctx context.Context, profile string, request dockermode.Request, out any, prepare ...func(composeProject string, request *dockermode.Request) *protocol.Error) *protocol.Error {
	// The control channel serves one Compose project; this container's
	// devtools service names it, as `docker serve check` does.
	servePath, e := a.dockerSocket(serveService, false)
	if e != nil {
		return e
	}
	serve, err := dockermode.Probe(ctx, servePath, "")
	if err != nil {
		if refused := dockerRefused(serveService, err); refused != nil {
			return refused
		}
		return dockerUnavailable(serveService, nil)
	}
	request.Project = serve.Project
	// The control service keeps records per profile identity; without one
	// the request names the profile of the served checkout.
	if profile == "" {
		p, e := a.resolveLifecycleProject(serve.Directory)
		if e != nil {
			return e
		}
		profile = p.Profile
	}
	profiles, e := a.dataDirectory()
	if e != nil {
		return e
	}
	readAt := time.Now().UTC()
	identity, _, err := values.ProfileIdentity(ctx, filepath.Dir(profiles), profile)
	if err != nil {
		return values.VaultError(ctx, err)
	}
	request.Profile, request.ProfileID, request.StorageGeneration, request.IdentityReadAt = profile, identity.ProfileID, identity.StorageGeneration, readAt
	// Messages name the profile as the user knows it after a rename.
	request.ProfileName = profile
	if registry, e := profilekey.ReadRegistry(filepath.Dir(profiles)); e == nil {
		for _, entry := range registry.Profiles {
			if entry.Storage == profile && entry.Name != "" {
				request.ProfileName = entry.Name
			}
		}
	}
	for _, complete := range prepare {
		if e := complete(serve.Project, &request); e != nil {
			return e
		}
	}
	path, e := a.dockerSocket(controlService, false)
	if e != nil {
		return e
	}
	err = dockermode.Call(ctx, path, request, out)
	if err == nil {
		return nil
	}
	if refused := dockerRefused(controlService, err); refused != nil {
		return refused
	}
	var refusal *dockermode.Refusal
	if errors.As(err, &refusal) {
		return protocol.NewError("docker_service_refused", refusal.Message, 3, map[string]any{"reason": refusal.Code})
	}
	var failure *dockermode.Failure
	if errors.As(err, &failure) {
		switch failure.Code {
		case "request_conflict":
			return protocol.NewError("request_conflict", failure.Message, 3, map[string]any{"reason": "request_conflict", "target": map[string]any{"kind": "request", "request_id": request.RequestID}})
		case "invalid_request", "controller_failed":
			return protocol.NewError("docker_control_failed", failure.Message, 1, map[string]any{"reason": failure.Code})
		}
		return dockerConditionError(dockermode.Condition{Code: failure.Code, Message: failure.Message, Next: failure.Next}, "")
	}
	if ctx.Err() != nil {
		// The control service carries the request on; the same ID resumes
		// or replays it.
		stopped := protocol.ContextError(ctx.Err())
		if request.Op == "run" && len(request.Commands) == 1 {
			stopped.Message += " The control service runs the job to its exit; `project logs " + request.Commands[0] + "` shows its output."
		} else if request.RequestID != "" {
			stopped.Message += " The control service continues request " + request.RequestID + "; run the same command with --request-id " + request.RequestID + " for its result."
			stopped.Details = map[string]any{"target": map[string]any{"kind": "request", "request_id": request.RequestID}}
		}
		return stopped
	}
	// The control service does not answer: the check explains why.
	remedy := protocol.Action{Argv: append(dockerGuide(serve.Project), "docker", "serve", "check"), Message: "Check the control channel and the engine conditions.", Effect: "read", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
	details := map[string]any{"reason": "not_serving", "target": map[string]any{"kind": "service", "name": controlService.compose}, "remedies": []protocol.Remedy{remedy}}
	message := "The docker-control service is not answering."
	if errors.Is(err, dockermode.ErrLost) && request.RequestID != "" {
		// It may have acted on the request before it stopped.
		message = "The docker-control service stopped before it answered, so this request may have taken effect."
		if request.Op == "run" && len(request.Commands) == 1 {
			message += " Once it answers again, `project status` shows a job that still runs and `project logs " + request.Commands[0] + "` its output."
		} else {
			message += " Once it answers again, run the same command with --request-id " + request.RequestID + " to finish it."
		}
		details["effects"], details["retry"] = "unknown", "inspect_first"
		details["target"] = map[string]any{"kind": "request", "request_id": request.RequestID}
	}
	return protocol.NewError("docker_control_unavailable", message, 3, details)
}

// dockerTargetsService reports whether a command runs a Compose service as
// devtools.toml is now.
func dockerTargetsService(p project.Context, command, service string) bool {
	c, ok := p.Commands[command]
	return ok && c.Compose != nil && c.Compose.Service == service
}

// dockerNamed reports whether name means a recorded service: the command
// that started it, or one that runs it since that command was renamed.
func dockerNamed(p project.Context, name string, s dockerctl.ServiceStatus) bool {
	return s.Command == name || dockerTargetsService(p, name, s.Service) && !dockerTargetsService(p, s.Command, s.Service)
}

// dockerCommand is the command that runs a recorded service now; empty when
// devtools.toml no longer has one.
func dockerCommand(p project.Context, s dockerctl.ServiceStatus) string {
	if dockerTargetsService(p, s.Command, s.Service) {
		return s.Command
	}
	return composeadapter.Targets(p)[s.Service]
}

// dockerRecorded is dockerTargets for a request about what already runs: it
// also accepts the name a running container was started with, which
// devtools.toml may no longer have as a Compose target.
func (a *App) dockerRecorded(ctx context.Context, p project.Context, names []string, words []string) *protocol.Error {
	var others []string
	for _, name := range names {
		if !p.Commands[name].Docker() {
			others = append(others, name)
		}
	}
	if len(others) == 0 {
		return nil
	}
	var status dockerctl.Status
	if e := a.callControl(ctx, p.Profile, dockermode.Request{Op: "services"}, &status); e == nil {
		others = slices.DeleteFunc(others, func(name string) bool {
			return slices.ContainsFunc(status.Services, func(s dockerctl.ServiceStatus) bool { return s.Command == name })
		})
	}
	_, e := dockerTargets(p, others, words)
	return e
}

// dockerLifecycleOutput keeps the host lifecycle fields and adds the Docker
// mode result with container IDs and guidance.
type dockerLifecycleOutput struct {
	lifecycle.Result
	Docker dockerctl.Result `json:"docker"`
	// Addresses reach the services this request started.
	Addresses []dockermode.IngressProxy `json:"addresses,omitempty"`
	// NextActions are what a service that did start still needs.
	NextActions []protocol.Remedy `json:"next_actions,omitempty"`
}

func (a *App) dockerLifecycle(ctx context.Context, request Request, action string) (any, *protocol.Error) {
	p, err := a.resolveLifecycleProject(request.Options["dir"])
	if err != nil {
		return nil, err
	}
	names := request.Args
	if action == lifecycle.ActionDown {
		// Without names, the control service stops everything it recorded,
		// whether or not devtools.toml still names it.
		err = a.dockerRecorded(ctx, p, names, []string{"project", action})
	} else {
		_, err = dockerTargets(p, names, []string{"project", action})
	}
	if err != nil {
		return nil, err
	}
	// The controller keys requests by the lowercase UUID form.
	id := strings.ToLower(request.Options["request-id"])
	if id == "" {
		id = tasks.ID()
	}
	call := dockermode.Request{Op: action, RequestID: id, Commands: names, NewVolumes: request.ListOptions["new-volume"]}
	// The default --timeout is the host process wait; a service with a
	// Compose healthcheck gets the time its schedule needs unless the user
	// chose a wait.
	if _, explicit := request.OptionOffsets["timeout"]; explicit && action != lifecycle.ActionDown {
		timeout, parseErr := time.ParseDuration(request.Options["timeout"])
		if parseErr != nil || timeout <= 0 || timeout > 10*time.Minute {
			return nil, argumentError("Expected a positive duration up to 10m.", "timeout")
		}
		call.ReadyTimeout = timeout
	}
	var result dockerctl.Result
	var prepare []func(string, *dockermode.Request) *protocol.Error
	if action != lifecycle.ActionDown {
		prepare = append(prepare, a.withDockerInputs(ctx, p, names, dockerInputChoice(request)))
	}
	if err := a.callControl(ctx, p.Profile, call, &result, prepare...); err != nil {
		return nil, err
	}
	out := dockerLifecycleOutput{Result: lifecycle.Result{Action: action, Profile: p.Profile, Directory: p.Root, Replayed: result.Replayed, Items: []lifecycle.Item{}}, Docker: result}
	ready := map[string]bool{}
	for _, item := range result.Items {
		converted := lifecycle.Item{Command: item.Command, Changed: item.Changed}
		switch item.Status {
		case dockerctl.StatusStarted, dockerctl.StatusReplaced, dockerctl.StatusRunning:
			converted.Status = "ready"
			ready[item.Service] = true
			if len(item.Next) > 0 {
				out.NextActions = append(out.NextActions, protocol.Action{Argv: item.Next, Message: item.Command + ": " + item.Reason, Effect: "system_write", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{}))
			}
		case dockerctl.StatusStopped:
			converted.Status = "stopped"
		case dockerctl.StatusAbsent:
			if action == lifecycle.ActionDown && len(request.Args) == 0 {
				// Without names, down stops what runs.
				continue
			}
			converted.Status = "failed"
			converted.Condition = &lifecycle.Condition{Code: "process_not_found", Message: "No Docker mode container is running for this command.", Details: map[string]any{"command": item.Command}}
			if item.Reason != "" {
				converted.Condition.Message = item.Reason
			}
		default:
			converted.Status = "failed"
			code := "docker_start_failed"
			if item.Status == dockerctl.StatusHeld {
				code = "docker_start_held"
			}
			details := map[string]any{"service": item.Service}
			if len(item.Next) > 0 {
				details["remedies"] = []protocol.Remedy{dockerNext(item)}
			}
			converted.Condition = &lifecycle.Condition{Code: code, Message: item.Reason, Details: details}
		}
		out.Changed = out.Changed || item.Changed
		out.Items = append(out.Items, converted)
	}
	if e := dockerBatchFailure(out); e != nil {
		return nil, e
	}
	if len(ready) > 0 && len(p.DockerProxies) > 0 {
		// The services run either way; `project status` explains a gateway
		// that has no address.
		if ingress, err := a.dockerAddresses(ctx, p); err == nil {
			for _, proxy := range ingress.Proxies {
				if ready[proxy.Service] {
					out.Addresses = append(out.Addresses, proxy)
				}
			}
		}
	}
	return out, nil
}

// dockerStatus answers `project status` from the recorded containers as the
// engine shows them now.
func (a *App) dockerStatus(ctx context.Context, request Request) (any, *protocol.Error) {
	p, err := a.resolveLifecycleProject(request.Options["dir"])
	if err != nil {
		return nil, err
	}
	if err := a.dockerRecorded(ctx, p, request.Args, []string{"project", "status"}); err != nil {
		return nil, err
	}
	status, err := a.dockerRecords(ctx, p)
	if err != nil {
		return nil, err
	}
	if len(request.Args) > 0 {
		var selected []dockerctl.ServiceStatus
		for _, s := range status.Services {
			if slices.ContainsFunc(request.Args, func(name string) bool { return dockerNamed(p, name, s) }) {
				selected = append(selected, s)
			}
		}
		status.Services = append([]dockerctl.ServiceStatus{}, selected...)
	}
	next := []protocol.Remedy{}
	if status.Ingress != nil && status.Ingress.Condition != nil && len(status.Ingress.Condition.Next) > 0 {
		c := status.Ingress.Condition
		effect := "system_write"
		if contains(c.Next, "ps") {
			effect = "read"
		}
		next = append(next, protocol.Action{Argv: c.Next, Message: c.Message, Effect: effect, Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{}))
	}
	for _, s := range status.Services {
		if len(s.Next) > 0 {
			// `project logs` reads; `project up` starts a container.
			effect := "system_write"
			if contains(s.Next, "logs") {
				effect = "read"
			}
			next = append(next, protocol.Action{Argv: s.Next, Message: s.Command + ": " + firstNonEmpty(s.Reason, s.State), Effect: effect, Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{}))
		}
	}
	for _, u := range status.Unrecorded {
		if len(u.Next) == 0 {
			// Another profile's volume: reported in docker.unrecorded only.
			continue
		}
		next = append(next, protocol.Action{Argv: u.Next, Message: u.Kind + " " + u.ID + " " + u.Reason, Effect: "system_write", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{}))
	}
	return map[string]any{
		"profile": p.Profile, "directory": p.Root, "items": []any{}, "complete": true,
		"observations": []any{}, "diagnostics": []any{}, "next_actions": next, "docker": status,
	}, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (a *App) dockerLogs(ctx context.Context, request Request) (any, *protocol.Error) {
	p, err := a.resolveLifecycleProject(request.Options["dir"])
	if err != nil {
		return nil, err
	}
	if err := a.dockerRecorded(ctx, p, request.Args, []string{"project", "logs"}); err != nil {
		return nil, err
	}
	var logs struct {
		ID      string `json:"id"`
		Command string `json:"command"`
		Content string `json:"content"`
	}
	// The values of the service, read again, let the control service mask
	// its logs after it restarted; a locked vault leaves that to the values
	// it still holds.
	if err := a.callControl(ctx, p.Profile, dockermode.Request{Op: "logs", Commands: request.Args[:1]}, &logs, a.rereadInputs(ctx, p, request.Args[0])); err != nil {
		return nil, err
	}
	return map[string]any{"id": logs.ID, "command": logs.Command, "content": logs.Content}, nil
}

// rereadInputs reads a running service's values again with the env and
// bundle it started with, which its status names. Values that cannot be
// read are left out: the control service uses what it still holds.
func (a *App) rereadInputs(ctx context.Context, p project.Context, command string) func(string, *dockermode.Request) *protocol.Error {
	choice, names := inputChoice{}, []string{command}
	var status dockerctl.Status
	if a.callControl(ctx, p.Profile, dockermode.Request{Op: "services"}, &status) == nil {
		for _, s := range status.Services {
			if dockerNamed(p, command, s) && s.Values != nil {
				env, bundle := s.Values.Env, s.Values.Bundle
				choice = inputChoice{env: &env, bundle: &bundle, inject: s.Values.Inject}
				if now := dockerCommand(p, s); now != "" {
					names = []string{now}
				}
			}
		}
	}
	return func(composeProject string, call *dockermode.Request) *protocol.Error {
		if inputs, e := a.dockerInputs(ctx, p, composeProject, names, choice); e == nil {
			call.Inputs = inputs
		}
		return nil
	}
}

// dockerPassword sets the password a PostgreSQL service's data volume keeps
// to the stored secret its running container received.
func (a *App) dockerPassword(ctx context.Context, request Request) (any, *protocol.Error) {
	p, err := a.resolveLifecycleProject(request.Options["dir"])
	if err != nil {
		return nil, err
	}
	if err := a.dockerRecorded(ctx, p, request.Args, []string{"project", "password"}); err != nil {
		return nil, err
	}
	var item dockerctl.Item
	if err := a.callControl(ctx, p.Profile, dockermode.Request{Op: "password", Commands: request.Args[:1]}, &item, a.rereadInputs(ctx, p, request.Args[0])); err != nil {
		return nil, err
	}
	return item, nil
}

// dockerRun runs a Compose target as a one-off job to its exit and passes
// on its output and exit code.
func (a *App) dockerRun(ctx context.Context, streams IO, request Request) (any, *protocol.Error) {
	p, err := a.resolveStoredProject(".", "")
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"profile", "replace", "proxy", "no-proxy"} {
		if _, explicit := request.OptionOffsets[name]; explicit {
			return nil, argumentError("--"+name+" is not available in Docker mode yet.", name)
		}
	}
	if len(request.Child) > 0 {
		return nil, argumentError("Arguments after the command name are not available in Docker mode yet.", "command")
	}
	if _, err := dockerTargets(p, request.Args, []string{"run"}); err != nil {
		return nil, err
	}
	var result dockerctl.Result
	if err := a.callControl(ctx, p.Profile, dockermode.Request{Op: "run", RequestID: tasks.ID(), Commands: request.Args}, &result, a.withDockerInputs(ctx, p, request.Args, dockerInputChoice(request))); err != nil {
		return nil, err
	}
	for _, item := range result.Items {
		if item.Dependency {
			if item.Status != dockerctl.StatusStarted && item.Status != dockerctl.StatusReplaced && item.Status != dockerctl.StatusRunning {
				return nil, dockerItemError(item)
			}
			continue
		}
		if item.Status != dockerctl.StatusExited || item.ExitCode == nil {
			return nil, dockerItemError(item)
		}
		if item.Logs != nil {
			_, _ = streams.Out.Write([]byte(item.Logs.Stdout))
			_, _ = streams.Err.Write([]byte(item.Logs.Stderr))
			if item.Logs.Truncated {
				_, _ = fmt.Fprintln(streams.Err, "devtools: the start of the output was dropped; the last 1 MiB of each stream is kept")
			}
		}
		if item.Reason != "" {
			_, _ = fmt.Fprintln(streams.Err, "devtools: "+item.Command+": "+item.Reason)
		}
		return processResult{ExitCode: *item.ExitCode}, nil
	}
	return nil, protocol.NewError("docker_control_failed", "The control service answered without the job result.", 1, nil)
}

// dockerBatchFailure reports a request some services did not complete, as the
// host does: every outcome, and for each failure its reason and next command.
func dockerBatchFailure(out dockerLifecycleOutput) *protocol.Error {
	var failed []string
	effects := "none"
	for _, item := range out.Items {
		if item.Condition != nil {
			failed = append(failed, item.Command)
		}
		if item.Changed {
			effects = "partial"
		}
	}
	if len(failed) == 0 {
		return nil
	}
	details := map[string]any{"phase": "observe", "retry": "inspect_first", "effects": effects, "action": out.Action, "items": out.Items}
	var remedies []protocol.Remedy
	for _, item := range out.Docker.Items {
		// Services held by one dependency share its command.
		if len(item.Next) > 0 && !slices.ContainsFunc(remedies, func(r protocol.Remedy) bool { return slices.Equal(r.Argv, item.Next) }) {
			remedies = append(remedies, dockerNext(item))
		}
	}
	if len(remedies) > 0 {
		details["remedies"] = remedies
	}
	return protocol.NewError("project_operation_failed", "Not completed: "+strings.Join(failed, ", ")+".", 3, details)
}

func dockerNext(item dockerctl.Item) protocol.Remedy {
	effect := "system_write"
	if contains(item.Next, "logs") || contains(item.Next, "check") {
		effect = "read"
	}
	return protocol.Action{Argv: item.Next, Message: "Resolve the condition above, then run the command again.", Effect: effect, Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
}

func dockerItemError(item dockerctl.Item) *protocol.Error {
	details := map[string]any{"reason": item.Status, "target": map[string]any{"kind": "service", "name": item.Service}}
	if len(item.Next) > 0 {
		details["remedies"] = []protocol.Remedy{dockerNext(item)}
	}
	code := "docker_start_failed"
	if item.Status == dockerctl.StatusHeld {
		code = "docker_start_held"
	}
	message := item.Reason
	if message == "" {
		message = item.Service + " is " + item.Status + "."
	}
	return protocol.NewError(code, message, 3, details)
}

// controlHandler serves lifecycle operations on the control socket. The
// engine is checked for every operation; the project is read only when a
// request is new, and everything after works from the recorded specs.
func (a *App) controlHandler(base dockermode.Status, client *dockermode.EngineClient, state string, recreate []string, log func(string)) (_ dockermode.Handler, _, _, _ func(context.Context)) {
	guide := dockerGuide(base.Project)
	// One lock covers the records of every profile: a request reads the
	// other profiles' records to tell their containers from unknown ones.
	var store sync.Mutex
	// The values this service delivered stay in its memory only.
	inputs := &dockerctl.Inputs{}
	entrances := &dockerctl.Entrances{}
	// One client, so its idle connections are used again.
	engineAPI := dockerengine.New(a.dockerEngineSocket())
	// controller serves one request. A request without a profile, such as
	// the startup volume report, works from the shared base, where every
	// profile's records count as another profile's.
	controller := func(ctx context.Context, r *dockermode.Request) (*dockerctl.Controller, error) {
		check, cancel := context.WithTimeout(ctx, dockermode.StatusTimeout)
		defer cancel()
		engine, condition := dockermode.CheckEngine(check, client, recreate)
		if condition != nil {
			return nil, &dockermode.Failure{Code: condition.Code, Message: condition.Message, Next: condition.Next}
		}
		c := &dockerctl.Controller{Engine: engineAPI, Targets: managedCommands(base.Directory), Store: dockerctl.Store{Root: state, Base: state}, Project: base.Project, EngineID: engine.ID, Workspace: base.Directory, Guide: guide, Lock: &store, Inputs: inputs}
		if r != nil {
			id := dockerctl.Identity{Profile: r.Profile, Name: r.ProfileName, ProfileID: r.ProfileID, StorageGeneration: r.StorageGeneration, ReadAt: r.IdentityReadAt}
			if !id.Valid() {
				return nil, &dockermode.Failure{Code: "invalid_request", Message: dockerctl.ErrIdentity.Error()}
			}
			// The store is picked under the records lock for a change and
			// without waiting for a read, so status never waits for a start.
			c.Resolve = func(write bool) (dockerctl.Store, error) {
				pick := dockerctl.PeekStore
				if write {
					pick = dockerctl.ProfileStore
				}
				s, err := pick(state, id)
				if err != nil {
					return s, &dockerctl.Failure{Code: "controller_failed", Message: "The control service cannot read its records for profile " + id.Profile + ": " + err.Error()}
				}
				return s, nil
			}
		}
		return c, nil
	}
	// prepare reports a project it cannot use as a dockerctl.Failure, which
	// a resumed request recognizes and answers with its recorded plan.
	prepare := func(ctx context.Context, commands []string) (dockerctl.Prepared, error) {
		snapshot, condition := dockermode.ReadProject(ctx, a.composeRunner(), base.Directory, base.Project, guide)
		if condition != nil {
			return dockerctl.Prepared{}, &dockerctl.Failure{Code: condition.Code, Message: condition.Message, Next: condition.Next}
		}
		prepared := dockerctl.Prepared{Specs: map[string]dockerspec.Spec{}, Commands: map[string]string{}}
		targets, err := composeadapter.Select(snapshot.Config, commands)
		if err != nil {
			return prepared, &dockerctl.Failure{Code: "invalid_request", Message: err.Error()}
		}
		for service, command := range targets {
			spec, rejections := snapshot.Model.Spec(snapshot.Config, command, dockerspec.KindService)
			if len(rejections) > 0 {
				return prepared, &dockerctl.Failure{Code: "compose_rejected", Message: rejections[0].Error(), Next: append(append([]string{}, guide...), "docker", "serve", "check")}
			}
			spec.Provenance.ConfigRevision = snapshot.Revision.Config
			prepared.Specs[service], prepared.Commands[service] = spec, command
		}
		return prepared, nil
	}
	handle := func(ctx context.Context, r dockermode.Request) (any, error) {
		c, err := controller(ctx, &r)
		if err != nil {
			return nil, err
		}
		switch r.Op {
		case "services":
			status, err := c.Status(ctx, slices.Collect(maps.Values(c.Targets)))
			return status, failure(err)
		case "published":
			published, err := c.Published(ctx, r.Service, r.Port)
			return published, failure(err)
		case "enter":
			entered, err := c.Enter(ctx, dockerctl.EntranceRequest{Service: r.Service, Port: r.Port, PublicKey: r.PublicKey, Hosts: r.Hosts}, entrances)
			return entered, failure(err)
		case "gateway":
			return nil, &dockermode.Failure{Code: "invalid_request", Message: "the devtools service runs the gateway"}
		case "logs":
			if len(r.Commands) != 1 {
				return nil, &dockermode.Failure{Code: "invalid_request", Message: "name one command"}
			}
			tail := r.Tail
			if tail <= 0 {
				tail = 2000
			}
			var content bytes.Buffer
			if err := c.Logs(ctx, r.Commands[0], tail, r.Inputs, &content, &content); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"id": "", "command": r.Commands[0], "content": content.String()}, nil
		case "password":
			if len(r.Commands) != 1 {
				return nil, &dockermode.Failure{Code: "invalid_request", Message: "name one command"}
			}
			item, err := c.Password(ctx, r.Commands[0], r.Inputs)
			return item, failure(err)
		}
		result, err := c.Apply(ctx, dockerctl.Request{Op: r.Op, RequestID: r.RequestID, Commands: r.Commands, NewVolumes: r.NewVolumes, ReadyTimeout: r.ReadyTimeout, Inputs: r.Inputs}, func(ctx context.Context) (dockerctl.Prepared, error) {
			return prepare(ctx, r.Commands)
		})
		return result, failure(err)
	}
	// report logs each unrecorded volume once, after the engine checks pass.
	report := func(ctx context.Context) {
		c, err := controller(ctx, nil)
		if err != nil {
			return
		}
		fresh, err := c.ReportOnce(ctx)
		if err != nil {
			log("cannot list unrecorded volumes: " + err.Error())
			return
		}
		for _, u := range fresh {
			log("volume " + u.ID + " " + u.Reason + ". Next: " + strings.Join(u.Next, " "))
		}
	}
	// watch delivers the values again to containers that restart, for as
	// long as the service runs; it reconnects after the engine goes away.
	watch := func(ctx context.Context) {
		for ctx.Err() == nil {
			if c, err := controller(ctx, nil); err == nil {
				if err := c.Redeliver(ctx, log); err != nil && ctx.Err() == nil {
					log("stopped following container restarts: " + err.Error())
				}
			}
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
	}
	leave := func(ctx context.Context) {
		if c, err := controller(ctx, nil); err == nil {
			if err := c.Leave(ctx, entrances); err != nil {
				log("cannot take the shared entrance off this project's network: " + err.Error())
			}
		}
	}
	return handle, report, watch, leave
}

// managedCommands maps the Compose targets of devtools.toml to their
// services as they are now, so a request finds a container under a renamed
// command, and status reports one Compose made for a service before Devtools
// ran it. An unreadable file leaves only what is recorded; the next request
// reports why it cannot be read.
func managedCommands(root string) map[string]string {
	file, e := projectfile.Read(filepath.Join(root, project.Filename))
	if e != nil {
		return nil
	}
	document, e := project.ParseDocument(file.Bytes, file.Path, root)
	if e != nil {
		return nil
	}
	targets := map[string]string{}
	for name, command := range document.Context.Commands {
		if command.Compose != nil {
			targets[name] = command.Compose.Service
		}
	}
	return targets
}

func failure(err error) error {
	var f *dockerctl.Failure
	if errors.As(err, &f) {
		return &dockermode.Failure{Code: f.Code, Message: f.Message, Next: f.Next}
	}
	return err
}
