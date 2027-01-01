// Package cli owns command registration, validation, and execution.
package cli

import (
	"context"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/cliui"
	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/doctor"
	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/lifecycle"
	"github.com/jinyongp/devtools/internal/notices"
	"github.com/jinyongp/devtools/internal/paths"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/proxy"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/valuesync/infisical"
	"github.com/jinyongp/devtools/internal/vault"
)

const uuidPattern = `^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`
const positiveIntegerPattern = `^[1-9][0-9]*$`

type IO struct {
	In  io.Reader
	Out io.Writer
	Err io.Writer
}

type Option struct {
	OperationID *operationIDPolicy `json:"-"`
	Unique      bool               `json:"unique,omitempty"`
	Completion  completionSource   `json:"-"`
	Repeatable  bool               `json:"repeatable,omitempty"`
	Boolean     bool               `json:"boolean,omitempty"`
	Required    bool               `json:"required"`
	Name        string             `json:"name"`
	Description string             `json:"description"`
	Default     string             `json:"default"`
	Pattern     string             `json:"pattern,omitempty"`
	MinLength   int                `json:"minLength,omitempty"`
	MaxLength   int                `json:"maxLength,omitempty"`
}

type Command struct {
	CompletionAction string                                                    `json:"-"`
	Collection       *collectionContract                                       `json:"-"`
	BodySchema       schemaSource                                              `json:"-"`
	Aliases          []string                                                  `json:"aliases"`
	Arguments        []Argument                                                `json:"arguments"`
	ChildArgs        bool                                                      `json:"accepts_child_args"`
	UniqueArgs       bool                                                      `json:"-"`
	OutputMode       OutputMode                                                `json:"output_mode"`
	InputOneOf       []map[string]any                                          `json:"-"`
	InputAllOf       []map[string]any                                          `json:"-"`
	StaticRules      []staticOptionRule                                        `json:"-"`
	Name             string                                                    `json:"name"`
	Description      string                                                    `json:"description"`
	Options          []Option                                                  `json:"options"`
	Output           schemaSource                                              `json:"-"`
	Run              func(context.Context, IO, Request) (any, *protocol.Error) `json:"-"`
}

// schemaSource builds a published schema. Every process registers all commands,
// so only schema and help output may pay for building one.
type schemaSource func() map[string]any

func contractSchema(name string) schemaSource {
	return func() map[string]any { return configcontract.Definition(name) }
}

// extendOutput adds to the published result schema.
func (c *Command) extendOutput(extend func(schema map[string]any)) {
	build := c.Output
	c.Output = func() map[string]any {
		schema := build()
		extend(schema)
		return schema
	}
}

type App struct {
	build            string
	version, commit  string
	actionContracts  *sync.Map
	observeOutput    func(IO) presentation.Environment
	buildDocument    func(string, []byte) (cliui.Document, error)
	renderDocument   func(cliui.Document, cliui.Options) ([]byte, error)
	vaultClient      func(context.Context, string) (*vault.SessionClient, error)
	userPaths        func() (paths.Directories, error)
	commands         []Command
	passphrasePrompt func(context.Context, IO, string) (string, *protocol.Error)
	dataDirectory    func() (string, *protocol.Error)
	proxyManager     func(string) proxy.Manager
	portProbe        ports.AvailabilityProbe
	lifecycleManager func(string) lifecycle.Manager
	isolatedRoot     string
	// configureHosts lets tests replace the OS hosts file and its writer.
	configureHosts func(*hosts.Manager)
	// Docker mode test seams; empty values use the image's Compose CLI and
	// engine socket.
	dockerCompose func(context.Context, ...string) ([]byte, error)
	engineSocket  string
	// valueProviders are the external services that exchange values.
	valueProviders []valuesync.Provider
}

type Argument struct {
	Completion completionSource `json:"-"`
	Name       string           `json:"name"`
	Required   bool             `json:"required"`
	Repeatable bool             `json:"repeatable,omitempty"`
	Pattern    string           `json:"pattern,omitempty"`
}
type Request struct {
	Scope         *collectionScope
	OutputFormat  presentation.Format
	Agent         bool
	Invocation    protocol.InvocationContext
	OptionOffsets map[string]int
	Options       map[string]string
	ListOptions   map[string][]string
	Args          []string
	Child         []string
	Help          bool
}
type processResult struct{ ExitCode int }

func object(properties map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

func stringSchema() map[string]any { return map[string]any{"type": "string"} }

func New(version, commit string) *App {
	a := &App{
		build:            proxy.RuntimeBuild(version, commit),
		version:          version,
		commit:           commit,
		actionContracts:  &sync.Map{},
		passphrasePrompt: readTerminalPassphrase,
		dataDirectory:    userDataDirectory,
		valueProviders:   []valuesync.Provider{infisical.CLI{}},
		proxyManager: func(data string) proxy.Manager {
			return proxy.Manager{Data: data, Build: proxy.RuntimeBuild(version, commit)}
		},
		lifecycleManager: func(data string) lifecycle.Manager {
			return lifecycle.Manager{Data: data, Processes: services.Store{Data: data}}
		},
	}
	a.commands = []Command{
		{Name: "license", Description: "Print third-party license notices included in this standalone executable.", OutputMode: OutputArtifact, Run: func(_ context.Context, streams IO, _ Request) (any, *protocol.Error) {
			if _, err := io.WriteString(streams.Out, notices.Text); err != nil {
				return nil, protocol.NewError("io_error", "Cannot write license notices.", 1, nil)
			}
			return nil, nil
		}},
		{Name: "init", Description: "Create project configuration in the current directory without overwriting existing files.", Options: []Option{
			{Name: "profile", Description: "Project profile identifier; defaults to the physical directory name for a new configuration.", Pattern: project.ProfilePattern, Completion: completeProfile, MinLength: 1, MaxLength: 128},
			{Name: "interactive", Boolean: true, Description: "Allow profile questions on real terminals with text output."},
			{Name: "no-interactive", Boolean: true, Description: "Never read input or ask profile questions."},
		}, Output: func() map[string]any {
			return changedItemOutput(object(map[string]any{"config_path": stringSchema(), "profile": stringSchema(), "profile_source": map[string]any{"enum": []string{"flag", "config", "directory", "prompt"}}, "profile_presence": map[string]any{"enum": []string{"existing", "absent", "unchecked"}}}, "config_path", "profile", "profile_source", "profile_presence"))
		}, Run: a.initProject},
		{Name: "help", Description: "Describe commands and their options.", Options: []Option{}, Run: func(context.Context, IO, Request) (any, *protocol.Error) { return a.catalog(), nil }},
		{Name: "version", Description: "Report build and protocol versions.", Options: []Option{}, Output: func() map[string]any {
			return object(map[string]any{
				"version":          stringSchema(),
				"commit":           stringSchema(),
				"protocol_version": map[string]any{"type": "integer", "const": protocol.ProtocolVersion},
			}, "version", "commit", "protocol_version")
		}, Run: func(context.Context, IO, Request) (any, *protocol.Error) {
			return map[string]any{"version": version, "commit": commit, "protocol_version": protocol.ProtocolVersion}, nil
		}},
		{Name: "schema", Description: "Describe the machine interface using JSON Schema.", Options: []Option{}, Run: func(context.Context, IO, Request) (any, *protocol.Error) { return a.catalog(), nil }},
		{Name: "project inspect", Description: "Resolve a project profile and user data paths without reading secrets.", Options: []Option{
			{Name: "dir", Description: "Directory to search from.", Default: ".", MinLength: 1},
			{Name: "profile", Description: "Explicit profile; bypasses configuration lookup.", Pattern: project.ProfilePattern, Completion: completeProfile, MinLength: 1, MaxLength: 128},
		}, Output: func() map[string]any {
			return object(map[string]any{
				"item":  object(map[string]any{"profile": stringSchema(), "source": map[string]any{"enum": []string{"flag", "file"}}, "config_path": stringSchema(), "root": stringSchema()}, "profile", "source"),
				"paths": object(map[string]any{"config": stringSchema(), "data": stringSchema(), "cache": stringSchema(), "runtime": stringSchema()}, "config", "data", "cache"),
			}, "item", "paths")
		}, Run: a.inspect},
	}
	a.registerVault()
	a.registerTools()
	a.registerCommands()
	a.registerRemote()
	a.registerConfig()
	a.registerImport()
	a.registerBundles()
	a.registerValueUsage()
	a.registerValueSync()
	a.registerValueLinks()
	a.registerValueExecutions()
	a.registerValueRunners()
	a.registerTasks()
	a.registerDocker(version, commit)
	a.registerEntrance()
	a.registerDoctor()
	a.registerDiagnostics()
	a.registerPorts()
	a.registerProxy()
	a.registerCA()
	a.registerBackup()
	a.registerProfiles()
	a.registerProcesses()
	a.registerProcessRequests()
	a.registerProjectLifecycle()
	a.registerCleanup()
	a.registerUpdate(version)
	a.registerCompletion()
	for i := range a.commands {
		if a.commands[i].Name == "proxy list" {
			a.commands[i].Description = "List current project routes and instance problems; select --all-profiles for every profile and global scope."
			for j := range a.commands[i].Options {
				o := &a.commands[i].Options[j]
				if o.Name == "profile" {
					o.Description = "Show one profile across all its worktrees."
				}
				if o.Name == "global" {
					o.Description = "Show global routes only; excludes --profile."
				}
			}
		}
		if a.commands[i].Name == "command run" {
			for j := range a.commands[i].Options {
				if a.commands[i].Options[j].Name == "env" {
					o := &a.commands[i].Options[j]
					o.Description = "Override the configured command env and enable injection; an empty value selects common. Omission inherits the saved command env. Direct execution defaults to common. Use command explain to inspect the effective selection."
					o.Pattern = "^$|" + project.ProfilePattern
					o.MinLength = 0
				}
			}
		}
		a.commands[i].Options = append(a.commands[i].Options, Option{Name: "isolated-root", MinLength: 1, Description: "Use independent config/data/cache/runtime; shared OS mutations are prohibited."})
		if a.commands[i].Name == "schema" || a.commands[i].Name == "help" {
			a.commands[i].Arguments = []Argument{{Name: "command"}, {Name: "subcommand"}, {Name: "action"}, {Name: "operation"}}
			a.commands[i].Output = func() map[string]any { return map[string]any{"type": "object"} }
			if a.commands[i].Name == "schema" {
				a.commands[i].Description = "List command groups or return one command's JSON schema."
				a.commands[i].Options = []Option{{Name: "all", Boolean: true, Description: "Return the complete catalog (large output)."}}
			} else {
				a.commands[i].Description = "Show concise text usage for a command or group."
				a.commands[i].OutputMode = OutputText
			}
		}
	}
	for i := range a.commands {
		a.collectionContract(&a.commands[i])
		operationIDResultContract(&a.commands[i])
		staticContract(&a.commands[i])
		previewResultContract(&a.commands[i])
		if a.commands[i].OutputMode == "" {
			a.commands[i].OutputMode = OutputJSON
		}
		if a.commands[i].Aliases == nil {
			a.commands[i].Aliases = []string{}
		}
		if a.commands[i].Arguments == nil {
			a.commands[i].Arguments = []Argument{}
		}
	}
	return a
}

func (a *App) inspect(ctx context.Context, streams IO, request Request) (any, *protocol.Error) {
	options := request.Options
	p, err := a.resolveStoredProject(options["dir"], options["profile"])
	if err != nil {
		return nil, err
	}
	dirs, pathErr := a.currentPaths()
	if pathErr != nil {
		return nil, directoryError(pathErr)
	}
	return struct {
		Item  project.Context   `json:"item"`
		Paths paths.Directories `json:"paths"`
	}{p, dirs}, nil
}

func (a *App) Run(ctx context.Context, args []string, streams IO) int {
	ctx = doctor.WithCache(ctx)
	if len(args) == 1 && args[0] == "__complete" {
		return a.completeDynamic(ctx, streams, false)
	}
	if len(args) == 2 && args[0] == "__complete" && args[1] == "--describe" {
		return a.completeDynamic(ctx, streams, true)
	}
	operation := "devtools"
	observe := a.observeOutput
	if observe == nil {
		observe = observeOutputEnvironment
	}
	environment := observe(streams)
	output := outputController{app: a, streams: streams, environment: environment, operation: operation, decision: presentation.Decision{Format: presentation.FormatJSON}}
	fail := output.failure
	rootOptions, rootErr := parseRootOptions(args)
	if rootErr != nil {
		return fail(rootErr)
	}
	selection, selectionErr := presentation.Select(presentation.FormatInput{Present: rootOptions.FormatSet, Raw: rootOptions.Format}, environment.FormatEnv)
	if selectionErr != nil {
		return fail(formatError("DEVTOOLS_FORMAT requires auto, text, or json.", 0, true))
	}
	output.decision, _ = presentation.Resolve(selection, presentation.Detection{Signals: environment.Signals}, environment.Stdout.IsTerminal, presentation.Adaptable)
	rootPrefix := rootOptions.IsolatedRoot
	args = rootOptions.CommandArgs
	if len(args) == 0 || (len(args) == 1 && (args[0] == "--help" || args[0] == "-h")) {
		args = []string{"help"}
	}
	if len(args) == 1 && args[0] == "--version" {
		args = []string{"version"}
	}
	var selected *Command
	var rest []string
	for i := range a.commands {
		for _, name := range append([]string{a.commands[i].Name}, a.commands[i].Aliases...) {
			words := strings.Fields(name)
			if len(args) >= len(words) && strings.Join(args[:len(words)], " ") == name && (selected == nil || len(words) > len(args)-len(rest)) {
				selected, rest = &a.commands[i], args[len(words):]
			}
		}
	}
	if args[0] == "help" || args[0] == "schema" || (selected == nil && (args[len(args)-1] == "--help" || args[len(args)-1] == "-h") && !strings.Contains(strings.Join(args[:len(args)-1], " "), "--")) {
		schema := args[0] == "schema"
		targetArgs := args[1:]
		if len(targetArgs) == 1 && (targetArgs[0] == "--help" || targetArgs[0] == "-h") {
			schema = false
			targetArgs = []string{args[0]}
		}
		if args[0] != "help" && !schema {
			targetArgs = args[:len(args)-1]
		}
		capability := presentation.Native
		if schema {
			capability = presentation.MachineOnly
		}
		var formatErr error
		output.decision, formatErr = presentation.Resolve(selection, presentation.Detection{Signals: environment.Signals}, environment.Stdout.IsTerminal, capability)
		if e := protocol.ContextError(ctx.Err()); e != nil {
			return fail(e)
		}
		if schema && len(targetArgs) == 1 && targetArgs[0] == "--all" {
			if formatErr != nil {
				return fail(formatError("Machine discovery requires JSON; use --format auto or json.", formatOffset(rootOptions), false))
			}
			return output.success(a.catalog())
		}
		data, text, found := a.discovery(strings.Join(targetArgs, " "), schema)
		if !found {
			group := targetArgs
			for len(group) > 0 {
				group = group[:len(group)-1]
				if _, _, valid := a.discovery(strings.Join(group, " "), false); valid {
					break
				}
			}
			argv := append([]string{"devtools", "help"}, group...)
			return fail(protocol.NewError("invalid_argument", "Unknown help or schema target. Inspect the nearest valid command group.", 2, map[string]any{"remedies": []protocol.Remedy{{Argv: argv, RequiredInputs: []string{}, Message: "List commands in the nearest valid group.", Effect: "read"}}}))
		}
		var err error
		if schema {
			if formatErr != nil {
				return fail(formatError("Machine discovery requires JSON; use --format auto or json.", formatOffset(rootOptions), false))
			}
			return output.success(data)
		} else {
			err = writeHelp(streams.Out, styledHelp(text, textOptions(environment, false).SGR))
		}
		if err != nil {
			return fail(protocol.NewError("io_error", "Cannot write output.", 1, nil))
		}
		return 0
	}
	if selected == nil {
		if e := protocol.ContextError(ctx.Err()); e != nil {
			return fail(e)
		}
		err := a.unknownCommand(args)
		mapArgumentSources(err, rootOptions.OriginalOffsets)
		return fail(err)
	}
	request, parseErr := parseRequest(*selected, rest)
	capability := presentation.Adaptable
	if selected.Name == "config schema" && !(parseErr == nil && request.Help) {
		capability = presentation.MachineOnly
	} else if selected.OutputMode != OutputJSON || parseErr == nil && request.Help {
		capability = presentation.Native
	}
	var formatErr error
	output.decision, formatErr = presentation.Resolve(selection, presentation.Detection{Signals: environment.Signals}, environment.Stdout.IsTerminal, capability)
	if e := protocol.ContextError(ctx.Err()); e != nil {
		return fail(e)
	}
	operation = selected.Name
	output.operation = operation
	consumed := len(args) - len(rest)
	if parseErr != nil {
		mapArgumentSources(parseErr, rootOptions.OriginalOffsets[consumed:])
		return fail(parseErr)
	}
	if formatErr != nil {
		return fail(formatError("Machine discovery requires JSON; use --format auto or json.", formatOffset(rootOptions), false))
	}
	for name, offset := range request.OptionOffsets {
		request.OptionOffsets[name] = rootOptions.OriginalOffsets[consumed+offset]
	}
	if request.Help {
		_, text, _ := a.discovery(selected.Name, false)
		if writeHelp(streams.Out, styledHelp(text, textOptions(environment, false).SGR)) != nil {
			return fail(protocol.NewError("io_error", "Cannot write output.", 1, nil))
		}
		return 0
	}
	if err := platformCommand(selected.Name); err != nil {
		return fail(err)
	}
	if rootPrefix != "" && request.Options["isolated-root"] != "" {
		return fail(argumentError("Specify the isolation root once.", "isolated-root"))
	}
	root := request.Options["isolated-root"]
	if root == "" {
		root = rootPrefix
	}
	if root != "" {
		dirs, err := paths.Isolated(root)
		if err != nil {
			return fail(protocol.WithStorageDetails(argumentError("Cannot resolve isolation root.", "isolated-root"), "paths", "resolve_isolation_root", "isolated_root", err))
		}
		oldRoot, oldDirectory := a.isolatedRoot, a.dataDirectory
		a.isolatedRoot = dirs.IsolatedRoot
		a.dataDirectory = func() (string, *protocol.Error) { return dirs.Data + "/profiles", nil }
		defer func() { a.isolatedRoot = oldRoot; a.dataDirectory = oldDirectory }()
	}
	request.Invocation.Operation = selected.Name
	if selected.Name == "command run" && len(request.Args) == 0 && len(request.Child) > 0 {
		for i, word := range rest {
			if word == "--" {
				offset := rootOptions.OriginalOffsets[consumed+i+1]
				request.Invocation.ExecutableOffset = &offset
				break
			}
		}
	}
	request.Invocation.Directory, _ = os.Getwd()
	if dirs, e := a.currentPaths(); e == nil {
		request.Invocation.IsolatedRoot = dirs.IsolatedRoot
	}
	request.Invocation.RootSource = "default"
	if root != "" {
		request.Invocation.RootSource = "flag"
	} else if request.Invocation.IsolatedRoot != "" {
		request.Invocation.RootSource = "env"
	}
	operationID := prepareOperationID(*selected, &request)
	output.invocation = request.Invocation
	output.requestID = request.Options["request-id"]
	if selected.Collection != nil && len(request.ListOptions["columns"]) > 0 && output.decision.Format != presentation.FormatText {
		argv := collectionArgv(*selected, request, request.Options["cursor"])
		return fail(protocol.NewError("invalid_argument", "--columns requires text output. Select --format text explicitly, including in agents and pipes.", 2, map[string]any{"phase": "parse", "field": "columns", "remedies": []protocol.Remedy{protocol.LocalAction(argv, nil, "Read the same selection as a text table.", "read").Remedy(request.Invocation)}}))
	}
	output.displayContext = commandDisplayContext(*selected, request)
	if selected.Collection != nil && len(request.ListOptions["columns"]) > 0 {
		for _, name := range request.ListOptions["columns"] {
			display := ""
			if name == "state" || name == "current_state" {
				display = "state"
			}
			if name == "exec" {
				display = "argv"
			}
			if name == "last_attempt" {
				display = "attempt"
			}
			if name == "ended_at" {
				display = "ended"
			}
			output.displayContext.Columns = append(output.displayContext.Columns, presentation.ViewColumn{Path: selected.Collection.Columns[name], Label: strings.ReplaceAll(name, "_", " "), Display: display})
		}
	}
	request.OutputFormat, request.Agent = output.decision.Format, len(environment.Signals) > 0
	if selected.Collection == nil {
		if failure := a.resolveProfileOption(selected.Name, request); failure != nil {
			return fail(failure)
		}
	}
	runContext, finishProgress := output.progressContext(ctx, selected.OutputMode)
	defer finishProgress()
	data, err := selected.Run(runContext, streams, request)
	if err != nil {
		finishProgress()
		if err.Details == nil {
			err.Details = map[string]any{}
		}
		if _, ok := err.Details["target"]; !ok {
			target := map[string]any{"kind": strings.ReplaceAll(strings.Fields(selected.Name)[0], "-", "_"), "name": selected.Name}
			// A provider is where values go, not what the command is about.
			if len(request.Args) > 0 && selected.Arguments[0].Name != "provider" {
				target["name"] = request.Args[0]
			}
			for _, key := range []string{"profile", "env", "bundle", "dir"} {
				if value, ok := request.Options[key]; ok {
					field := key
					if key == "dir" {
						field = "directory"
					}
					target[field] = value
				}
			}
			err.Details["target"] = target
		}
		if id := request.Options["request-id"]; id != "" && err.Details["request_id"] == nil {
			err.Details["request_id"] = id
		}
		return fail(err)
	}
	output.handlerReturned = true
	if _, processOutput := data.(processResult); processOutput && selected.OutputMode != OutputPassthrough {
		finishProgress()
		return fail(protocol.NewError("internal_error", "Command output does not match its declared mode.", 1, nil))
	}
	if selected.OutputMode == OutputJSON && request.Options["cursor"] == "" && (selected.Collection == nil || selected.Collection.NativePage) {
		data = a.displayProfileNames(selected.Name, data, false)
	}
	if operationID != "" {
		result := publicResultObject(data)
		if result == nil {
			finishProgress()
			return fail(output.outputError("internal_error", "Operation output must be an object."))
		}
		// Preserve a domain's existing canonical identity, such as vault rewrap's
		// lowercase UUID. Other commands receive the invocation ID as metadata.
		if id, ok := result["request_id"].(string); ok && id != "" {
			output.requestID = id
		} else {
			result["request_id"] = operationID
		}
		data = result
	}
	if selected.Name == "process start" || selected.Name == "project up" || selected.Name == "proxy start" || selected.Name == "proxy up" || selected.Name == "expose start" && request.Options["provider"] != "local" {
		if item := publicResultObject(data); item["changed"] == true && item["replayed"] != true && request.Options["no-proxy"] != "true" && request.Options["proxy"] != "false" {
			a.scheduleInstallation(runContext)
		}
	}
	a.maintainAfterWrite(runContext, selected.Name, request)
	finishProgress()
	if selected.OutputMode == OutputPassthrough {
		if result, ok := data.(processResult); ok {
			return result.ExitCode
		}
		return fail(protocol.NewError("internal_error", "Process command did not return an exit status.", 1, nil))
	}
	// A successful handler owns its commit outcome; cancellation arriving after
	// publication must not replace that result with an ambiguous failure.
	if selected.OutputMode == OutputText || selected.OutputMode == OutputArtifact {
		if data != nil {
			return fail(protocol.NewError("internal_error", "Command output does not match its declared mode.", 1, nil))
		}
		return 0
	}
	if selected.OutputMode != OutputJSON {
		return fail(protocol.NewError("internal_error", "Command output does not match its declared mode.", 1, nil))
	}
	return output.success(data)
}
