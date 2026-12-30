package cli

import (
	"context"
	"path/filepath"
	"time"

	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/lifecycle"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/services"
)

func readinessSchema() map[string]any {
	return configcontract.Definition("ReadinessObservation")
}

func processExecutionSchema() map[string]any {
	return object(map[string]any{
		"mode":             map[string]any{"type": "string", "enum": []string{"foreground", "managed"}},
		"control":          processControlSchema(),
		"cleanup":          processCleanupSchema(),
		"ready_configured": map[string]any{"type": "boolean"},
		"readiness":        readinessSchema(),
		"id":               stringSchema(),
		"profile":          stringSchema(),
		"instance_id":      stringSchema(),
		"directory":        stringSchema(),
		"command":          stringSchema(),
		"env":              stringSchema(),
		"selection":        stringSchema(), "bundle_override": stringSchema(),
		"env_override":  map[string]any{"type": []string{"string", "null"}},
		"inject":        map[string]any{"type": "boolean"},
		"capture_logs":  map[string]any{"type": "boolean"},
		"created_at":    stringSchema(),
		"started_at":    map[string]any{"type": []string{"string", "null"}},
		"ended_at":      map[string]any{"type": []string{"string", "null"}},
		"exit_code":     map[string]any{"type": []string{"integer", "null"}},
		"reason":        stringSchema(),
		"state":         stringSchema(),
		"previous_id":   stringSchema(),
		"output":        outputPlanSchema(),
		"input_version": inputVersionSchema(), "value_watch": valueWatchSchema(), "value_apply": valueApplySchema(), "auto_origin": stringSchema(), "auto_restarts": arraySchema(stringSchema()),
		"input_snapshot_id": stringSchema(), "launch_phase": stringSchema(), "outage": map[string]any{"type": "boolean"},
		"proxy_mode": map[string]any{"type": "boolean"}, "network_snapshot_id": stringSchema(), "isolated_root": stringSchema(),
	}, "mode", "control", "cleanup", "ready_configured", "id", "profile", "instance_id", "directory", "command", "env", "env_override", "capture_logs", "created_at", "started_at", "ended_at", "exit_code", "reason", "state")
}

func processControlSchema() map[string]any {
	return object(map[string]any{
		"state":  map[string]any{"type": "string", "enum": []string{"available", "unavailable", "lost", "ended"}},
		"reason": stringSchema(), "stop": boolSchema(), "restart": boolSchema(), "check": boolSchema(),
	}, "state", "reason", "stop", "restart", "check")
}

func processCleanupSchema() map[string]any {
	return object(map[string]any{
		"scope":  map[string]any{"type": "string", "enum": []string{"process_group", "windows_job", "unknown"}},
		"state":  map[string]any{"type": "string", "enum": []string{"not_requested", "pending", "complete", "unknown"}},
		"reason": stringSchema(),
	}, "scope", "state", "reason")
}

func processNavigationSchema() map[string]any {
	// Services without a current execution have no mode/control/cleanup. The
	// execution definition stays strict; navigation also contains attempt data.
	return map[string]any{"type": "object", "required": []string{"kind", "id", "state", "active_count"}, "properties": map[string]any{
		"kind": map[string]any{"enum": []string{"service", "execution", "preparation"}},
		"id":   stringSchema(), "state": stringSchema(), "command": stringSchema(), "execution_id": stringSchema(),
		"mode": map[string]any{"enum": []string{"foreground", "managed"}}, "control": processControlSchema(), "cleanup": processCleanupSchema(),
		"active_count": map[string]any{"type": "integer", "minimum": 0},
		"current":      arraySchema(map[string]any{"type": "object", "properties": map[string]any{"mode": map[string]any{"enum": []string{"foreground", "managed"}}, "control": processControlSchema(), "cleanup": processCleanupSchema()}}),
	}}
}

func lifecycleItemSchema() map[string]any {
	condition := object(map[string]any{
		"code":    stringSchema(),
		"message": stringSchema(),
		"details": map[string]any{"type": "object"},
	}, "code", "message")
	return object(map[string]any{
		"command":   stringSchema(),
		"status":    map[string]any{"enum": []string{"ready", "running", "stopped", "failed", "pending", "unchanged"}},
		"changed":   map[string]any{"type": "boolean"},
		"item":      processExecutionSchema(),
		"condition": condition,
	}, "command", "status", "changed")
}

func lifecycleOutputSchema() map[string]any {
	return object(map[string]any{
		"action":    map[string]any{"enum": []string{lifecycle.ActionUp, lifecycle.ActionDown, lifecycle.ActionRestart}},
		"profile":   stringSchema(),
		"directory": stringSchema(),
		"changed":   map[string]any{"type": "boolean"},
		"replayed":  map[string]any{"type": "boolean"},
		"items":     map[string]any{"type": "array", "items": lifecycleItemSchema()},
		// Present only inside the Docker mode devtools service.
		"docker":       map[string]any{"type": "object"},
		"addresses":    map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		"next_actions": arraySchema(remedySchema()),
	}, "action", "profile", "directory", "changed", "replayed", "items")
}

func projectStatusSchema() map[string]any {
	observation := object(map[string]any{
		"command": stringSchema(), "service": stringSchema(), "instance_id": stringSchema(),
		"port":  map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "maximum": 65535},
		"claim": map[string]any{"enum": []string{"active", "inactive", "unavailable"}},
		"owner": configcontract.Definition("OwnerObservation"), "port_observation": configcontract.Definition("PortObservation"), "listener": configcontract.Definition("ListenerObservation"),
		"allocation": configcontract.Definition("PortAllocation"),
		"control":    processControlSchema(), "state": map[string]any{"enum": []string{"available", "controlled", "untracked", "unmanaged", "unavailable"}}, "reason": stringSchema(),
		"execution_id": map[string]any{"type": "string", "format": "uuid"}, "owner_profile": stringSchema(), "owner_directory": stringSchema(), "remedies": arraySchema(remedySchema()),
	}, "command", "service", "instance_id", "port", "claim", "owner", "port_observation", "listener", "control", "state", "reason", "remedies")
	return object(map[string]any{
		"profile":   stringSchema(),
		"directory": stringSchema(),
		"items":     map[string]any{"type": "array", "items": processExecutionSchema()},
		"complete":  boolSchema(), "observations": arraySchema(observation), "diagnostics": arraySchema(configcontract.Definition("ObservationDiagnostic")), "next_actions": arraySchema(remedySchema()),
		// Present only inside the Docker mode devtools service.
		"docker": map[string]any{"type": "object"},
	}, "profile", "directory", "items", "complete", "observations", "diagnostics", "next_actions")
}

func (a *App) projectLifecycleManager() (lifecycle.Manager, *protocol.Error) {
	directory, err := a.dataDirectory()
	if err != nil {
		return lifecycle.Manager{}, err
	}
	data := filepath.Dir(directory)
	if a.lifecycleManager == nil {
		return lifecycle.Manager{}, protocol.NewError("internal_error", "Project lifecycle manager is unavailable.", 1, nil)
	}
	manager := a.lifecycleManager(data)
	if store, ok := manager.Processes.(services.Store); ok {
		directories, e := a.currentPaths()
		if e != nil {
			return manager, portFailure("io_error")
		}
		store.IsolatedRoot = directories.IsolatedRoot
		store.PrepareInput = a.prepareManagedInput
		manager.Processes = store
	}
	manager.Validate = func(ctx context.Context, p project.Context, name string, env, bundle *string) *protocol.Error {
		return a.checkSelectedProjectCommand(ctx, p, name, env, bundle, true)
	}
	manager.Preflight = func(ctx context.Context, p project.Context, name string, env, bundle *string) *protocol.Error {
		return a.checkSelectedProjectCommand(ctx, p, name, env, bundle, false)
	}
	return manager, nil
}

func (a *App) registerProjectLifecycle() {
	commandArgument := Argument{Name: "command", Required: true, Repeatable: true, Pattern: project.CommandPattern, Completion: completeCommand}
	optionalCommands := Argument{Name: "command", Repeatable: true, Pattern: project.CommandPattern, Completion: completeCommand}
	directory := Option{Name: "dir", Default: ".", MinLength: 1, Description: "Project directory."}

	a.commands = append(a.commands,
		Command{
			Name:        "project up",
			UniqueArgs:  true,
			Description: "Start one or more configured commands as a retry-safe project operation, automatically preparing declared served proxies.",
			Arguments:   []Argument{commandArgument},
			Options: []Option{
				directory,
				{Name: "proxy", Boolean: true, Description: "Require a matching route across the batch and prepare routes, including disabled routes; false skips preparation."},
				{Name: "no-proxy", Boolean: true, Description: "Skip proxy preparation without stopping existing routes."},
				{Name: "bundle", Pattern: project.ProfilePattern, Completion: completeSelection, Description: "Select all, none, or one shared value bundle for the batch."},
				{Name: "env", Pattern: project.ProfilePattern, Completion: completeEnv, MinLength: 1, Description: "Inject this environment for every selected command."},
				{Name: "capture-logs", Boolean: true, Description: "Retain bounded redacted output for every selected command."},
				{Name: "timeout", Default: "30s", Description: "Readiness wait per selected command, greater than zero and at most 10m."},
				{Name: "new-volume", Repeatable: true, Unique: true, Pattern: `^[A-Za-z0-9][A-Za-z0-9_.-]*$`, Description: "Docker mode: accept a new empty volume for this Compose volume whose recorded volume is gone; repeat for each."},
				requestIDOption(uuidPattern),
			},
			Output: lifecycleOutputSchema,
			Run:    a.projectUp,
		},
		Command{
			Name:        "project status",
			UniqueArgs:  true,
			Description: "Inspect project executions, service claims, TCP listeners and available controls.",
			Arguments:   []Argument{optionalCommands},
			Options:     []Option{directory, {Name: "profile", Pattern: project.ProfilePattern, Completion: completeProfile, Description: "Override the configured profile for this project inspection."}, {Name: "timeout", Default: "10s", Description: "Positive Go duration bounding the complete inspection."}},
			Output:      projectStatusSchema,
			Run:         a.projectStatus,
		},
		Command{
			Name:        "project restart",
			UniqueArgs:  true,
			Description: "Restart one or more active commands as a retry-safe project operation.",
			Arguments:   []Argument{commandArgument},
			Options: []Option{
				directory,
				{Name: "bundle", Pattern: project.ProfilePattern, Completion: completeSelection, Description: "Select all, none, or one shared value bundle for the batch."},
				{Name: "env", Pattern: project.ProfilePattern, Completion: completeEnv, MinLength: 1, Description: "Inject this environment for every restarted command."},
				{Name: "capture-logs", Boolean: true, Description: "Retain bounded redacted output for every restarted command."},
				{Name: "timeout", Default: "30s", Description: "Readiness wait per restarted command, greater than zero and at most 10m."},
				requestIDOption(uuidPattern),
			},
			Output: lifecycleOutputSchema,
			Run:    a.projectRestart,
		},
		Command{
			Name:        "project logs",
			Description: "Read retained output for one active command in the current project instance.",
			Arguments:   []Argument{{Name: "command", Required: true, Pattern: project.CommandPattern, Completion: completeCommand}},
			Options:     []Option{directory},
			Output: func() map[string]any {
				return object(map[string]any{
					"id":      stringSchema(),
					"command": stringSchema(),
					"content": stringSchema(),
				}, "id", "command", "content")
			},
			Run: a.projectLogs,
		},
		Command{
			Name:        "project password",
			Description: "Set a Docker mode PostgreSQL service's role to the stored password its container received, when its data volume keeps an earlier one.",
			Arguments:   []Argument{{Name: "command", Required: true, Pattern: project.CommandPattern, Completion: completeCommand}},
			Options:     []Option{directory},
			Output: func() map[string]any {
				return object(map[string]any{
					"command":      stringSchema(),
					"service":      stringSchema(),
					"status":       stringSchema(),
					"changed":      map[string]any{"type": "boolean"},
					"reason":       stringSchema(),
					"execution_id": stringSchema(),
					"container_id": stringSchema(),
				}, "command", "service", "status", "changed")
			},
			Run: a.projectPassword,
		},
		Command{
			Name:        "project down",
			UniqueArgs:  true,
			Description: "Stop selected or all active managed executions for the current project instance.",
			Arguments:   []Argument{optionalCommands},
			Options: []Option{
				directory,
				requestIDOption(uuidPattern),
			},
			Output: lifecycleOutputSchema,
			Run:    a.projectDown,
		},
	)
}

func (a *App) resolveLifecycleProject(directory string) (project.Context, *protocol.Error) {
	p, err := a.resolveStoredProject(directory, "")
	if err != nil {
		return project.Context{}, err
	}
	if p.Source != "file" || p.Root == "" {
		return project.Context{}, protocol.NewError("project_not_found", "Project lifecycle requires devtools.toml.", 3, nil)
	}
	return p, nil
}

func (a *App) projectUp(ctx context.Context, streams IO, request Request) (any, *protocol.Error) {
	return a.projectMutation(ctx, streams, request, lifecycle.ActionUp)
}

func (a *App) projectMutation(ctx context.Context, streams IO, request Request, action string) (any, *protocol.Error) {
	if dockerMode() {
		return a.dockerLifecycle(ctx, request, action)
	}
	if len(request.ListOptions["new-volume"]) > 0 {
		return nil, argumentError("--new-volume applies only inside the Docker mode devtools service.", "new-volume")
	}
	input := lifecycle.Request{Action: action, Commands: append([]string{}, request.Args...), RequestID: request.Options["request-id"]}
	if action != lifecycle.ActionDown {
		timeout, parseErr := time.ParseDuration(request.Options["timeout"])
		if parseErr != nil || timeout <= 0 || timeout > 10*time.Minute {
			return nil, argumentError("Expected a positive duration up to 10m.", "timeout")
		}
		input.Timeout = timeout
	}
	if bundle, ok := request.Options["bundle"]; ok {
		input.Bundle = &bundle
	}
	if env, ok := request.Options["env"]; ok {
		input.Env = &env
	}
	if capture, ok := request.Options["capture-logs"]; ok {
		value := capture == "true"
		input.Capture = &value
	}
	mode := network.PrepareAuto
	if action == lifecycle.ActionUp {
		var e *protocol.Error
		mode, e = preparationMode(request.Options)
		if e != nil {
			return nil, e
		}
	}
	manager, err := a.projectLifecycleManager()
	if err != nil {
		return nil, err
	}
	a.networkLifecycle(&manager, streams)
	if out, recovered, e := manager.RecoverRequest(ctx, input, request.Options["dir"], mode); recovered || e != nil {
		return out, e
	}
	p, err := a.resolveLifecycleProject(request.Options["dir"])
	if err != nil {
		recorded, readErr := manager.HasRequest(input.RequestID)
		if readErr != nil {
			return nil, readErr
		}
		if recorded {
			return nil, services.RequestRecoveryError("project", input.RequestID)
		}
		return nil, err
	}
	guarded := p
	if action == lifecycle.ActionDown {
		if guarded, err = withHostRuns(ctx, manager, p, input.Commands); err != nil {
			return nil, err
		}
	}
	if e := execution.DockerModeError(guarded, input.Commands, dockerDirectory(request, p.Root), "system_write", dockerArgv([]string{"project", action}, request)); e != nil {
		return nil, e
	}
	input.Project = p
	if action != lifecycle.ActionDown {
		if err := a.prepareLifecycle(ctx, &manager, &input, mode, streams, request.Options["dir"]); err != nil {
			return nil, err
		}
	}
	return manager.Apply(ctx, input)
}

func (a *App) projectRestart(ctx context.Context, streams IO, request Request) (any, *protocol.Error) {
	return a.projectMutation(ctx, streams, request, lifecycle.ActionRestart)
}

func (a *App) projectDown(ctx context.Context, streams IO, request Request) (any, *protocol.Error) {
	return a.projectMutation(ctx, streams, request, lifecycle.ActionDown)
}

func (a *App) projectStatus(ctx context.Context, _ IO, request Request) (any, *protocol.Error) {
	if dockerMode() {
		return a.dockerStatus(ctx, request)
	}
	p, err := a.resolveLifecycleProject(request.Options["dir"])
	if err != nil {
		return nil, err
	}
	if profile := request.Options["profile"]; profile != "" {
		p.Profile = profile
	}
	timeout, parseErr := time.ParseDuration(request.Options["timeout"])
	if parseErr != nil || timeout <= 0 {
		return nil, argumentError("--timeout requires a positive Go duration.", "timeout")
	}
	manager, err := a.projectLifecycleManager()
	if err != nil {
		return nil, err
	}
	guarded, err := withHostRuns(ctx, manager, p, request.Args)
	if err != nil {
		return nil, err
	}
	if e := execution.DockerModeError(guarded, request.Args, dockerDirectory(request, p.Root), "read", dockerArgv([]string{"project", "status"}, request)); e != nil {
		return nil, e
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if inspector, ok := manager.Processes.(interface {
		InspectProject(context.Context, project.Context, []string) (services.ProjectInspection, *protocol.Error)
	}); ok {
		inspection, condition := inspector.InspectProject(ctx, p, request.Args)
		if parent.Err() == context.Canceled {
			condition = protocol.ContextError(parent.Err())
			condition.Details = map[string]any{"report": inspection}
			return nil, condition
		}
		return inspection, condition
	}
	items, err := manager.Status(ctx, p, request.Args)
	if err != nil {
		return nil, err
	}
	return services.ProjectInspection{Profile: p.Profile, Directory: p.Root, Complete: false, Items: items, Observations: []services.ServiceObservation{}, Diagnostics: []map[string]any{{"code": "unsupported_service_inspection", "details": map[string]any{}}}, NextActions: []protocol.Remedy{}}, nil
}

// projectPassword applies only inside the devtools service of a Docker mode
// project; on the host it points there.
func (a *App) projectPassword(ctx context.Context, _ IO, request Request) (any, *protocol.Error) {
	if dockerMode() {
		return a.dockerPassword(ctx, request)
	}
	p, err := a.resolveLifecycleProject(request.Options["dir"])
	if err != nil {
		return nil, err
	}
	if command, ok := p.Commands[request.Args[0]]; !ok {
		return nil, protocol.NewError("command_not_found", "devtools.toml has no command "+request.Args[0]+".", 3, map[string]any{"command": request.Args[0]})
	} else if !command.Docker() {
		return nil, protocol.NewError("docker_mode_required", request.Args[0]+" runs on the host; project password sets the password of a PostgreSQL Compose service in Docker mode.", 3, map[string]any{"reason": "host_command", "command": request.Args[0]})
	}
	if e := execution.DockerModeError(p, request.Args, dockerDirectory(request, p.Root), "system_write", dockerArgv([]string{"project", "password"}, request)); e != nil {
		return nil, e
	}
	return nil, protocol.NewError("docker_mode_required", "project password runs in the devtools service of a Docker mode project.", 3, map[string]any{"reason": "docker_mode"})
}

func (a *App) projectLogs(ctx context.Context, _ IO, request Request) (any, *protocol.Error) {
	if dockerMode() {
		return a.dockerLogs(ctx, request)
	}
	p, err := a.resolveLifecycleProject(request.Options["dir"])
	if err != nil {
		return nil, err
	}
	manager, err := a.projectLifecycleManager()
	if err != nil {
		return nil, err
	}
	guarded, err := withHostRuns(ctx, manager, p, request.Args)
	if err != nil {
		return nil, err
	}
	if e := execution.DockerModeError(guarded, request.Args, dockerDirectory(request, p.Root), "read", dockerArgv([]string{"project", "logs"}, request)); e != nil {
		return nil, e
	}
	command := request.Args[0]
	items, statusErr := manager.Status(ctx, p, []string{command})
	if statusErr != nil {
		return nil, statusErr
	}
	if len(items) == 0 {
		return nil, protocol.NewError("process_not_found", "No active managed execution exists for the selected project command.", 3, map[string]any{"command": command})
	}
	if len(items) != 1 {
		return nil, protocol.NewError("process_conflict", "Multiple active executions exist for the selected project command.", 3, map[string]any{"command": command, "count": len(items)})
	}
	store, storeErr := a.serviceStore()
	if storeErr != nil {
		return nil, storeErr
	}
	content, logErr := store.Logs(ctx, items[0].ID)
	if logErr != nil {
		return nil, logErr
	}
	return map[string]any{"id": items[0].ID, "command": command, "content": content}, nil
}
