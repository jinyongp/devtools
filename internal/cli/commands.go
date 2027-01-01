package cli

import (
	"context"
	"sort"

	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/redact"
	"github.com/jinyongp/devtools/internal/values"
)

type projectCommandSummary struct {
	ValuesUpdate string                  `json:"values_update"`
	Selection    string                  `json:"selection"`
	Output       redact.Policy           `json:"output"`
	Name         string                  `json:"name"`
	Mode         string                  `json:"mode"`
	Compose      *project.ComposeService `json:"compose"`
	Exec         []string                `json:"exec"`
	Inject       bool                    `json:"inject"`
	Env          string                  `json:"env"`
	Serve        []string                `json:"serve"`
	RunOn        []string                `json:"run_on"`
}

type projectCommandBinding struct {
	Proxy    string  `json:"proxy,omitempty"`
	Format   string  `json:"format,omitempty"`
	Port     string  `json:"port,omitempty"`
	Profile  string  `json:"profile,omitempty"`
	Instance string  `json:"instance,omitempty"`
	Template *string `json:"template,omitempty"`
}

type projectCommandReady struct {
	Exec    []string `json:"exec"`
	Timeout string   `json:"timeout"`
}

type projectCommandRequirements struct {
	Tools map[string]project.Tool `json:"tools"`
	Vars  []string                `json:"vars"`
	Secs  []string                `json:"secs"`
}

type projectCommandDetails struct {
	ValuesUpdate string                           `json:"values_update"`
	Selection    string                           `json:"selection"`
	Output       redact.Policy                    `json:"output"`
	Name         string                           `json:"name"`
	Mode         string                           `json:"mode"`
	Compose      *project.ComposeService          `json:"compose"`
	Exec         []string                         `json:"exec"`
	Inject       bool                             `json:"inject"`
	Env          string                           `json:"env"`
	Serve        []string                         `json:"serve"`
	Bind         map[string]projectCommandBinding `json:"bind"`
	Requirements projectCommandRequirements       `json:"requirements"`
	Ready        *projectCommandReady             `json:"ready"`
	RunOn        []string                         `json:"run_on"`
	Inputs       []string                         `json:"inputs"`
	Outputs      []string                         `json:"outputs"`
}

func projectCommandSummarySchema() map[string]any {
	return object(map[string]any{
		"values_update": map[string]any{"enum": []string{"notify", "restart"}},
		"output":        outputPolicySchema(),
		"selection":     stringSchema(),
		"name":          stringSchema(),
		"mode":          map[string]any{"enum": []string{"host", "docker"}},
		"compose":       projectCommandComposeSchema(),
		"exec":          map[string]any{"type": "array", "items": stringSchema()},
		"inject":        map[string]any{"type": "boolean"},
		"env":           stringSchema(),
		"serve":         map[string]any{"type": "array", "items": stringSchema()},
		"run_on":        map[string]any{"type": "array", "items": stringSchema()},
	}, "name", "mode", "compose", "exec", "inject", "env", "serve", "run_on")
}

// A Compose target's exec is an optional override of the image command.
func projectCommandComposeSchema() map[string]any {
	compose := object(map[string]any{"service": stringSchema()}, "service")
	compose["type"] = []string{"object", "null"}
	return compose
}

func projectCommandRequirementsSchema() map[string]any {
	output := configcontract.Definition("VersionOutput")["$defs"].(map[string]any)["VersionOutput"]
	tool := object(map[string]any{
		"executable":     stringSchema(),
		"version":        stringSchema(),
		"version_exact":  stringSchema(),
		"version_args":   map[string]any{"type": "array", "items": stringSchema()},
		"version_output": output,
	}, "executable", "version", "version_args")
	return object(map[string]any{
		"tools": map[string]any{"type": "object", "additionalProperties": tool},
		"vars":  map[string]any{"type": "array", "items": stringSchema()},
		"secs":  map[string]any{"type": "array", "items": stringSchema()},
	}, "tools", "vars", "secs")
}

func projectCommandDetailsSchema() map[string]any {
	binding := object(map[string]any{
		"proxy": stringSchema(), "format": map[string]any{"enum": []string{"number", "url"}},
		"port":     stringSchema(),
		"profile":  stringSchema(),
		"instance": stringSchema(),
		"template": stringSchema(),
	})
	ready := object(map[string]any{
		"exec":    map[string]any{"type": "array", "items": stringSchema()},
		"timeout": stringSchema(),
	}, "exec", "timeout")
	ready["type"] = []string{"object", "null"}
	fields := projectCommandSummarySchema()["properties"].(map[string]any)
	fields["bind"] = map[string]any{"type": "object", "additionalProperties": binding}
	fields["requirements"] = projectCommandRequirementsSchema()
	fields["ready"] = ready
	fields["inputs"] = map[string]any{"type": "array", "items": stringSchema()}
	fields["outputs"] = map[string]any{"type": "array", "items": stringSchema()}
	return object(fields, "name", "mode", "compose", "exec", "inject", "env", "serve", "bind", "requirements", "ready", "run_on", "inputs", "outputs")
}

func (a *App) registerCommands() {
	a.registerNetworkEnv()
	projectOptions := []Option{{Name: "dir", Default: ".", MinLength: 1, Description: "Project directory."}}
	a.commands = append(a.commands,
		Command{
			Name:        "command list",
			Aliases:     []string{"cmd list"},
			Description: "List configured project commands and their execution summary.",
			Options:     projectOptions,
			Output: func() map[string]any {
				return object(map[string]any{
					"profile": stringSchema(),
					"items":   map[string]any{"type": "array", "items": projectCommandSummarySchema()},
				}, "profile", "items")
			},
			Run: a.listProjectCommands,
		},
		Command{
			Name:        "command inspect",
			Aliases:     []string{"cmd inspect"},
			Description: "Show the effective definition of one configured project command.",
			Options:     projectOptions,
			Arguments:   []Argument{{Name: "command", Required: true, Pattern: project.CommandPattern, Completion: completeCommand}},
			Output: func() map[string]any {
				return object(map[string]any{
					"profile": stringSchema(),
					"item":    projectCommandDetailsSchema(),
					"values":  inputObservationSchema(),
				}, "profile", "item")
			},
			Run: a.inspectProjectCommand,
		},
		Command{
			Name:        "command run",
			Aliases:     []string{"cmd run", "run"},
			Description: "Execute a configured command, automatically preparing declared served proxies. Put devtools options before its name and child arguments after it. Use -- PROGRAM to execute a program directly.",
			Options:     profileOptions(true),
			Arguments:   []Argument{{Name: "command", Pattern: project.CommandPattern, Completion: completeCommand}},
			ChildArgs:   true,
			OutputMode:  OutputPassthrough,
			Run:         a.runCommand,
		},
	)
	for index := range a.commands {
		if a.commands[index].Name == "command run" {
			a.commands[index].Options = append(a.commands[index].Options, outputOptions()...)
			a.commands[index].Options = append(a.commands[index].Options, Option{Name: "bundle", Pattern: project.ProfilePattern, Completion: completeSelection, Description: "Select all, none, or one shared value bundle; overrides command and project selection."})
			a.commands[index].Options = append(a.commands[index].Options, Option{Name: "on", Pattern: project.ProfilePattern, Completion: completePlace, Description: "Run on a host of [remote.hosts], or on this computer with local; overrides run_on."})
			a.commands[index].Options = append(a.commands[index].Options, Option{Name: "proxy", Boolean: true, Description: "Require matching declared routes and prepare them, including disabled routes; false skips preparation."})
			a.commands[index].Options = append(a.commands[index].Options, Option{Name: "no-proxy", Boolean: true, Description: "Skip proxy preparation; existing routes and listeners remain unchanged."})
			a.commands[index].Options = append(a.commands[index].Options, Option{Name: "replace", Boolean: true, Description: "Start this service command in the current terminal, replacing its verified execution in this project if one is running."})
		}
	}
}

func (a *App) listProjectCommands(_ context.Context, _ IO, request Request) (any, *protocol.Error) {
	p, err := a.resolveStoredProject(request.Options["dir"], "")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(p.Commands))
	for name := range p.Commands {
		names = append(names, name)
	}
	sort.Strings(names)
	commands := make([]projectCommandSummary, 0, len(names))
	for _, name := range names {
		summary := summarizeProjectCommand(p, name)
		resolved, e := execution.ResolveConfigured(p, name, nil, nil)
		if e != nil {
			return nil, e
		}
		summary.Selection = resolved.Selection
		commands = append(commands, summary)
	}
	return map[string]any{"profile": p.Profile, "items": commands}, nil
}

func (a *App) inspectProjectCommand(ctx context.Context, _ IO, request Request) (any, *protocol.Error) {
	p, err := a.resolveStoredProject(request.Options["dir"], "")
	if err != nil {
		return nil, err
	}
	name := request.Args[0]
	if _, exists := p.Commands[name]; !exists {
		return nil, protocol.NewError("command_not_found", "The selected project command is not defined.", 3, nil)
	}
	details := describeProjectCommand(p, name)
	resolved, e := execution.ResolveConfigured(p, name, nil, nil)
	if e != nil {
		return nil, e
	}
	details.Selection = resolved.Selection
	store, e := a.serviceStore()
	if e != nil {
		return nil, e
	}
	current, e := store.InspectCommandValues(ctx, resolved)
	observation := values.ObserveInput(nil, current, e)
	if e == nil {
		observation.Reason = "declared_only"
	}
	return map[string]any{"profile": p.Profile, "item": details, "values": observation}, nil
}

func summarizeProjectCommand(p project.Context, name string) projectCommandSummary {
	command := p.Commands[name]
	return projectCommandSummary{
		ValuesUpdate: command.ValueUpdatePolicy(),
		Output:       redact.Policy{Mode: command.Output, Stdout: command.Stdout, Stderr: command.Stderr}.Normalize(),
		Name:         name,
		Mode:         command.Mode(),
		Compose:      command.Compose,
		Exec:         append([]string{}, command.Exec...),
		Inject:       command.Inject,
		Env:          command.Env,
		Serve:        append([]string{}, command.Serve...),
		RunOn:        p.Places(command),
	}
}

func describeProjectCommand(p project.Context, name string) projectCommandDetails {
	command := p.Commands[name]
	bind := make(map[string]projectCommandBinding, len(command.Bind))
	for key, binding := range command.Bind {
		bind[key] = projectCommandBinding{
			Proxy: binding.Proxy, Format: binding.Format,
			Port:     binding.Port,
			Profile:  binding.Profile,
			Instance: binding.Instance,
			Template: binding.Template,
		}
	}
	var ready *projectCommandReady
	if command.Ready != nil {
		ready = &projectCommandReady{Exec: append([]string{}, command.Ready.Exec...), Timeout: command.Ready.Duration().String()}
	}
	return projectCommandDetails{
		ValuesUpdate: command.ValueUpdatePolicy(),
		Output:       redact.Policy{Mode: command.Output, Stdout: command.Stdout, Stderr: command.Stderr}.Normalize(),
		Name:         name,
		Mode:         command.Mode(),
		Compose:      command.Compose,
		Exec:         append([]string{}, command.Exec...),
		Inject:       command.Inject,
		Env:          command.Env,
		Serve:        append([]string{}, command.Serve...),
		Bind:         bind,
		Requirements: describeProjectCommandRequirements(p.Requirements.Merge(command.Requirements)),
		Ready:        ready,
		RunOn:        p.Places(command),
		Inputs:       append([]string{}, command.Inputs...),
		Outputs:      append([]string{}, command.Outputs...),
	}
}

func describeProjectCommandRequirements(requirements project.Requirements) projectCommandRequirements {
	tools := make(map[string]project.Tool, len(requirements.Tools))
	for name, tool := range requirements.Tools {
		tools[name] = tool.WithDefaults(name)
	}
	return projectCommandRequirements{
		Tools: tools,
		Vars:  append([]string{}, requirements.Vars...),
		Secs:  append([]string{}, requirements.Secs...),
	}
}
