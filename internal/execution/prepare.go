package execution

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/doctor"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
)

// Dependencies supplies user-global stores needed to prepare one command.
// Callers keep ownership of user path/config discovery.
type Dependencies struct {
	SelectedSnapshot func(context.Context, string, string, bool, string) (*values.Snapshot, *protocol.Error)
	StdoutTTY        bool
	StderrTTY        bool
	CaptureOutput    bool
	IsolatedRoot     string
	VaultDirectory   string
	Serving          ports.ServingPreparation
	ValueSnapshot    func(context.Context, string, string, bool) (*values.Snapshot, *protocol.Error)
	ValuesDirectory  string
	Ports            ports.Store
	PortDefaults     []int
}

// DependenciesFor derives the stores required by one effective command from the
// user-global data/config roots without creating or mutating storage.
func DependenciesFor(command Command, dataRoot, configRoot string) (Dependencies, *protocol.Error) {
	dependencies := Dependencies{VaultDirectory: filepath.Join(dataRoot, "vault")}
	if command.NeedsValues() {
		dependencies.ValuesDirectory = filepath.Join(dataRoot, "profiles")
		dependencies.SelectedSnapshot = func(ctx context.Context, profile, env string, inject bool, selection string) (*values.Snapshot, *protocol.Error) {
			return values.CaptureCurrent(ctx, dataRoot, profile, env, inject, time.Now(), selection)
		}
	}
	if len(command.Bind)+len(command.Serve) > 0 {
		defaults, err := ports.DefaultRange(filepath.Join(configRoot, "config.toml"))
		if err != nil {
			return Dependencies{}, err
		}
		dependencies.Ports = ports.Store{Directory: filepath.Join(dataRoot, "ports")}
		dependencies.PortDefaults = defaults
	}
	return dependencies, nil
}

// Prepared contains the side-effect-bounded result of command preparation.
// Release must be called after non-preview port preparation.
type Prepared struct {
	mode             string
	checks           []doctor.Check
	Assignments      []ports.Assignment
	Input            *InputPayload
	probeEnvironment []string
	Command          Command
	Args             []string
	Injected         map[string]string
	State            *values.State
	PathOverride     *string
	SearchOverrides  map[string]string
	Release          func()
}

// NeedsValues reports whether preparing the command must inspect profile values.
func (c Command) NeedsValues() bool {
	return c.Inject || len(c.Requirements.Vars)+len(c.Requirements.Secs) > 0 || len(c.Bind) > 0
}

// Prepare loads values, applies the selected environment, resolves bindings,
// and optionally claims served ports.
func Prepare(ctx context.Context, command Command, dependencies Dependencies, preview bool) (Prepared, *protocol.Error) {
	return prepare(ctx, command, dependencies, preview, nil)
}

func prepare(ctx context.Context, command Command, dependencies Dependencies, preview bool, managedParentEnvironment *[]string) (result Prepared, failure *protocol.Error) {
	defer progress.Begin(ctx, "Preparing command inputs and service ports")()
	var state *values.State
	defer func() {
		if state.PreparationChanged() {
			protocol.WithEffects(failure, "partial")
		}
	}()
	if command.NeedsValues() {
		var err *protocol.Error
		state, err = readExecutionState(ctx, command, dependencies)
		if err != nil {
			return Prepared{}, err
		}
		if preview {
			if envErr := state.CheckEnv(command.Env); envErr != nil {
				return Prepared{}, envErr
			}
		}
	}
	prepared, err := prepareResolved(ctx, command, state, dependencies, preparationOptions{preview: preview, injectValues: !preview, managedParentEnvironment: managedParentEnvironment, parentEnvironment: managedParentEnvironment})
	if err != nil {
		return Prepared{Command: command, State: state, Release: func() {}}, err
	}
	return prepared, nil
}

// Preview resolves diagnostic bindings and ports from an already observed value
// snapshot without injecting that snapshot into a child environment. A nil state
// is valid so doctor can continue after reporting unreadable value storage.
func Preview(ctx context.Context, command Command, state *values.State, dependencies Dependencies) (Prepared, *protocol.Error) {
	return prepareResolved(ctx, command, state, dependencies, preparationOptions{preview: true})
}

type preparationOptions struct {
	parentEnvironment        *[]string
	preview                  bool
	injectValues             bool
	managedParentEnvironment *[]string
	validateInvocation       func(Prepared) *protocol.Error
}

func prepareResolved(ctx context.Context, command Command, state *values.State, dependencies Dependencies, options preparationOptions) (Prepared, *protocol.Error) {
	if dependencies.Ports.Owner.Kind == "" {
		dependencies.Ports.Owner = ports.RunOwner{Kind: "foreground", Command: command.Name, ExecutionID: command.ExecutionID}
	}
	out, err := initialPreparation(command, state, options.injectValues)
	if err != nil {
		return Prepared{}, err
	}
	if options.managedParentEnvironment != nil && !hasBoundExecutable(command) {
		environment, err := managedEnvironment(command, state, *options.managedParentEnvironment)
		if err != nil {
			return Prepared{}, err
		}
		if err = checkManagedArguments(command, out.Args, environment); err != nil {
			return Prepared{}, err
		}
	}
	if len(command.Bind)+len(command.Serve) == 0 {
		if options.validateInvocation != nil {
			if e := options.validateInvocation(out); e != nil {
				return out, e
			}
		}
		return out, nil
	}
	if command.Network != nil {
		if e := ValidateNetwork(command, dependencies); e != nil {
			return out, e
		}
		definitions := make(map[string]project.Port, len(command.Project.Ports))
		for name, definition := range command.Project.Ports {
			definitions[name] = definition
		}
		for name, number := range command.Network.Ports {
			definition := definitions[name]
			definition.Expression = nil
			definition.Port = &number
			definitions[name] = definition
		}
		command.Project.Ports = definitions
	}
	parent := os.Environ()
	if options.parentEnvironment != nil {
		parent = *options.parentEnvironment
	}
	prepareBindings := func(bound ports.Prepared) *protocol.Error {
		if command.Network != nil {
			for key, value := range command.Network.Bindings {
				if bound.Bind[key] != value {
					return protocol.NewError("network_snapshot_changed", "The prepared network binding changed before launch.", 3, nil)
				}
			}
		}
		out.applyBindings(bound.Args, bound.Bind)
		if command.Network != nil && command.Network.IsolatedRoot != "" {
			out.Injected["DEVTOOLS_ISOLATED_ROOT"] = command.Network.IsolatedRoot
		}
		if options.validateInvocation != nil {
			return options.validateInvocation(out)
		}
		return nil
	}
	prepared, release, err := dependencies.Ports.PrepareForLauncher(ctx, command.Project, command.projectCommand(), command.Env, state, dependencies.PortDefaults, options.preview, parent, dependencies.Serving, prepareBindings)
	if err != nil {
		return out, err
	}
	out.Release = release
	out.Assignments = prepared.Assignments
	return out, nil
}

func initialPreparation(command Command, state *values.State, injectValues bool) (Prepared, *protocol.Error) {
	out := Prepared{Command: command, Args: command.Arguments(), Injected: map[string]string{}, State: state, Release: func() {}}
	if injectValues && command.Inject && state != nil {
		injected, err := state.Environment(command.Env)
		if err != nil {
			return Prepared{}, err
		}
		out.Injected = injected
	}
	if err := validateInjectedKeyspace(command, out.Injected); err != nil {
		return Prepared{}, err
	}
	return out, nil
}

func (p *Prepared) applyBindings(args []string, bindings map[string]string) {
	p.Args = append(args, p.Command.ExtraArgs...)
	for key, value := range bindings {
		p.Injected[key] = value
	}
	p.SearchOverrides = bindingSearchEnvironment(bindings)
	if path, ok := p.SearchOverrides["PATH"]; ok {
		p.PathOverride = &path
	}
}

// PrepareWithBindings combines selected values and bindings. The network
// planner uses temporary port assignments to do this before publication.
func PrepareWithBindings(command Command, state *values.State, bindings map[string]string, mode string) (Prepared, *protocol.Error) {
	p, err := initialPreparation(command, state, true)
	if err != nil {
		return Prepared{}, err
	}
	p.mode = mode
	if len(command.Bind)+len(command.Serve) > 0 {
		args, e := project.ExpandExec(command.Exec, bindings)
		if e != nil {
			return Prepared{}, e
		}
		p.applyBindings(args, bindings)
	}
	if root := command.Invocation.IsolatedRoot; root != "" {
		p.Injected["DEVTOOLS_ISOLATED_ROOT"] = root
	}
	return p, nil
}

func ValidateNetwork(command Command, dependencies Dependencies) *protocol.Error {
	snapshot := command.Network
	if snapshot == nil {
		return nil
	}
	fail := func() *protocol.Error {
		return protocol.NewError("network_snapshot_changed", "Network configuration or assignment changed; start a new operation.", 3, nil)
	}
	source, e := command.Project.NetworkSources()
	if e != nil {
		return e
	}
	if source != snapshot.SourceDigest {
		return fail()
	}
	st, e := dependencies.Ports.Read()
	if e != nil {
		return e
	}
	instance := st.Find(command.Project.Profile, "", command.Project.Root)
	if instance == nil || instance.ID != snapshot.InstanceID {
		return fail()
	}
	for name, port := range snapshot.Ports {
		assignment := st.Get(instance.ID, name)
		if assignment == nil || assignment.Port != port {
			return fail()
		}
	}
	for name, generation := range snapshot.Listeners {
		listener := st.Listener(name)
		if listener == nil || listener.Generation != generation {
			return fail()
		}
	}
	for _, expected := range snapshot.Activations {
		if !st.ActivationMatches(expected) {
			return fail()
		}
	}
	return nil
}

// Checks applies the shared structured requirement diagnostics. argv[0] is always
// checked; forceExecutable is retained for callers using the preparation API.
func (p Prepared) Checks(ctx context.Context, parentEnvironment []string, forceExecutable bool) []doctor.Check {
	defer progress.Begin(ctx, "Checking command requirements")()
	if p.mode == "" && forceExecutable {
		p.mode = "managed"
	}
	if p.Input != nil && p.checks != nil {
		return append([]doctor.Check{}, p.checks...)
	}
	if p.probeEnvironment != nil {
		parentEnvironment = append([]string{}, p.probeEnvironment...)
	}
	executable := ""
	if len(p.Args) > 0 {
		executable = p.Args[0]
	}
	return doctor.CheckRequirements(ctx, doctor.Input{
		Command:          p.Command.Name,
		Args:             p.Args,
		Mode:             p.mode,
		ReadyExec:        readyArguments(p.Command),
		Profile:          p.Command.Project.Profile,
		Directory:        p.Command.Directory,
		Env:              p.Command.Env,
		Requirements:     p.Command.Requirements,
		State:            p.State,
		Inject:           p.Command.Inject,
		Executable:       executable,
		ExecutableOffset: p.Command.Invocation.ExecutableOffset,
		Environment:      parentEnvironment,
		PathOverride:     p.PathOverride,
		SearchOverrides:  p.SearchOverrides,
		Source:           commandSource(p.Command),
	})
}

func commandSource(c Command) func([]string) configcontract.Source {
	if c.Project.Document == nil {
		return nil
	}
	return func(path []string) configcontract.Source { return c.Project.Document.CommandSource(c.Name, path) }
}

// validateInjectedKeyspace is shared by cold start and live-process validation.
// Invalid Windows bindings must not reach port preparation or tool probes, nor
// cause an existing managed process to stop before a replacement is preflighted.
func validateInjectedKeyspace(command Command, injected map[string]string) *protocol.Error {
	keys := make(map[string]string, len(injected)+len(command.Bind))
	for key, value := range injected {
		keys[key] = value
	}
	for key := range command.Bind {
		keys[key] = ""
	}
	if command.Network != nil {
		for key := range command.Network.Bindings {
			keys[key] = ""
		}
	}
	return process.ValidateEnvironment(keys)
}

// Validate performs only checks that are safe while an existing managed
// execution is still running. It does not claim ports or require served ports
// to be free. Bindings backed by a new port served by this same command may be
// deferred until the post-stop cold-start preflight.
func Validate(ctx context.Context, command Command, dependencies Dependencies, parentEnvironment []string) (failure *protocol.Error) {
	command.Invocation.IsolatedRoot = dependencies.IsolatedRoot
	if err := validateInjectedKeyspace(command, nil); err != nil {
		return err
	}
	var state *values.State
	defer func() {
		if state.PreparationChanged() {
			protocol.WithEffects(failure, "partial")
		}
	}()
	if command.NeedsValues() {
		var err *protocol.Error
		state, err = readExecutionState(ctx, command, dependencies)
		if err != nil {
			return PreparationFailure(ctx, command, parentEnvironment, "managed", err)
		}
		if envErr := state.CheckEnv(command.Env); envErr != nil {
			return envErr
		}
	}

	if command.Inject && state != nil {
		injected, err := state.Environment(command.Env)
		if err != nil {
			return err
		}
		if err := validateInjectedKeyspace(command, injected); err != nil {
			return err
		}
	}

	args := command.Arguments()
	pendingBindings := map[string]bool{}
	executableDeferred := false
	var pathOverride *string
	var searchOverrides map[string]string
	if len(command.Bind)+len(command.Serve) > 0 {
		portState, err := dependencies.Ports.Read()
		if err != nil {
			return err
		}
		bindings, pending, bindErr := portState.BindValidation(command.Project, command.projectCommand(), command.Env, state)
		if bindErr != nil {
			return bindErr
		}
		pendingBindings = pending
		searchOverrides = bindingSearchEnvironment(bindings)
		resolvedExec := make([]string, len(command.Exec))
		for index, argument := range command.Exec {
			deferred := false
			expanded, expandErr := project.Expand(argument, func(ref string) (string, bool) {
				if !strings.HasPrefix(ref, "bind.") {
					return "", false
				}
				name := strings.TrimPrefix(ref, "bind.")
				if pendingBindings[name] {
					deferred = true
					return "", true
				}
				value, ok := bindings[name]
				return value, ok
			})
			if expandErr != nil {
				return expandErr
			}
			if deferred {
				resolvedExec[index] = argument
				if index == 0 {
					executableDeferred = true
				}
			} else {
				resolvedExec[index] = expanded
			}
		}
		args = append(resolvedExec, command.ExtraArgs...)
		if path, ok := process.EnvironmentValue(bindings, "PATH"); ok {
			path := path
			pathOverride = &path
		}
	}

	requirements := command.Requirements
	executable := ""
	if len(args) > 0 && !executableDeferred {
		executable = args[0]
	}
	if pendingBindings["PATH"] {
		absoluteTools := map[string]project.Tool{}
		for name, tool := range requirements.Tools {
			if filepath.IsAbs(tool.WithDefaults(name).Executable) {
				absoluteTools[name] = tool
			}
		}
		requirements.Tools = absoluteTools
		if executable != "" && !filepath.IsAbs(executable) {
			executable = ""
		}
		pathOverride = nil
	}
	checks := doctor.CheckRequirements(ctx, doctor.Input{
		Command:          command.Name,
		Args:             args,
		Profile:          command.Project.Profile,
		Directory:        command.Directory,
		Env:              command.Env,
		Requirements:     requirements,
		State:            state,
		Inject:           command.Inject,
		CheckInjection:   true,
		CheckInvocation:  executable != "" && len(pendingBindings) == 0,
		Executable:       executable,
		ExecutableOffset: command.Invocation.ExecutableOffset,
		Environment:      parentEnvironment,
		PathOverride:     pathOverride,
		SearchOverrides:  searchOverrides,
		Mode:             "managed",
		ReadyExec:        readyArguments(command),
		Source:           commandSource(command),
	})
	if !ChecksPassed(checks) {
		return doctor.FailureFor(checks, command.Diagnostic("managed"))
	}
	return nil
}

// Preflight performs the non-mutating checks used before a managed cold start.
func Preflight(ctx context.Context, command Command, dependencies Dependencies, parentEnvironment []string) (failure *protocol.Error) {
	command.Invocation.IsolatedRoot = dependencies.IsolatedRoot
	prepared, err := prepare(ctx, command, dependencies, true, &parentEnvironment)
	if err != nil {
		return preparationFailure(ctx, command, parentEnvironment, "managed", prepared.State, err)
	}
	prepared.mode = "managed"
	defer func() {
		if prepared.State.PreparationChanged() {
			protocol.WithEffects(failure, "partial")
		}
	}()
	defer prepared.Release()
	environment, environmentErr := managedEnvironment(command, prepared.State, parentEnvironment)
	if environmentErr != nil {
		return environmentErr
	}
	environment = process.Environment(environment, prepared.Injected)
	if _, err := prepared.ResolveInvocation(environment, true); err != nil {
		checks := prepared.Checks(ctx, parentEnvironment, true)
		if failure := doctor.FailureFor(checks, command.Diagnostic("managed")); failure != nil {
			return failure
		}
		return err
	}

	checks := prepared.Checks(ctx, parentEnvironment, true)
	if !ChecksPassed(checks) {
		return doctor.FailureFor(checks, command.Diagnostic("managed"))
	}
	return nil
}

func readyArguments(c Command) []string {
	if c.Ready == nil {
		return nil
	}
	return c.Ready.Exec
}

func bindingSearchEnvironment(bindings map[string]string) map[string]string {
	selected := map[string]string{}
	for _, key := range []string{"PATH", "PATHEXT"} {
		if value, ok := process.EnvironmentValue(bindings, key); ok {
			selected[key] = value
		}
	}
	return selected
}

// ResolveInvocation validates the final command and, for managed execution,
// the readiness launcher. It accepts the effective child environment.
func (p Prepared) ResolveInvocation(environment []string, managed bool) (string, *protocol.Error) {
	environment = process.CompleteEnvironment(environment)
	path, err := process.ResolveInvocation(p.Args, p.Command.Directory, environment, managed)
	if err != nil {
		return "", err
	}
	if managed && p.Command.Ready != nil {
		if _, e := process.ResolveInvocation(p.Command.Ready.Exec, p.Command.Directory, environment, true); e != nil {
			e.Message = "Cannot launch the readiness check. " + e.Message
			return "", e
		}
	}
	return path, nil
}

// Environment overlays injected profile and binding values on the caller's
// process environment.
func (p Prepared) Environment(parent []string) []string {
	if p.Input != nil {
		input, e := p.Input.Open()
		if e != nil {
			return []string{}
		}
		defer input.Destroy()
		return append([]string{}, input.Environment...)
	}
	return process.Environment(parent, p.Injected)
}

// Execute runs a prepared command using either the regular foreground process
// path or a caller-provided managed-process runner.
func (p Prepared) Execute(ctx context.Context, parentEnvironment []string, runner process.Runner, in io.Reader, out, diagnostic io.Writer) (int, *protocol.Error) {
	return p.execute(ctx, parentEnvironment, runner, in, out, diagnostic, true)
}

// ExecuteForegroundService leaves progress available while the runner still has
// work before spawn. The foreground runner suspends it at terminal handoff.
func (p Prepared) ExecuteForegroundService(ctx context.Context, parentEnvironment []string, runner process.Runner, in io.Reader, out, diagnostic io.Writer) (int, *protocol.Error) {
	return p.execute(process.WithRunner(ctx, runner), parentEnvironment, nil, in, out, diagnostic, false)
}

func (p Prepared) execute(ctx context.Context, parentEnvironment []string, runner process.Runner, in io.Reader, out, diagnostic io.Writer, suspendProgress bool) (code int, failure *protocol.Error) {
	spawned := false
	beforeStart := ctx
	ctx = process.WithStarted(ctx, func() *protocol.Error {
		spawned = true
		return process.NotifyStarted(beforeStart)
	})
	defer func() {
		if spawned || p.State.PreparationChanged() {
			protocol.WithEffects(failure, "partial")
		}
	}()
	if p.Input != nil {
		return p.executeInput(ctx, runner, in, out, diagnostic, suspendProgress)
	}
	if err := process.ValidateEnvironment(p.Injected); err != nil {
		return 0, err
	}
	ctx = process.WithReadyProbe(ctx, p.Command.Ready)
	if e := process.ValidateExecInput(p.Args, p.Environment(parentEnvironment)); e != nil {
		return 0, e
	}
	if runner != nil {
		if err := process.ValidateManaged(p.Args, p.Command.Directory, p.Environment(parentEnvironment)); err != nil {
			return 0, err
		}
		ctx = process.WithRunner(ctx, runner)
	}
	if suspendProgress {
		defer progress.Suspend(ctx)()
	}
	return process.Execute(ctx, p.Args, p.Command.Directory, p.Environment(parentEnvironment), in, out, diagnostic)
}

// ChecksPassed reports whether every structured check succeeded.
func ChecksPassed(checks []doctor.Check) bool {
	return doctor.State(checks) == "ready"
}

// Managed preflight checks run before port probes and repeat after binding
// expansion. Only the selected execution environment determines PATH.
func managedEnvironment(command Command, state *values.State, parent []string) ([]string, *protocol.Error) {
	environment := parent
	if command.Inject && state != nil {
		injected, err := state.Environment(command.Env)
		if err != nil {
			return nil, err
		}
		environment = process.Environment(environment, injected)
	}
	return environment, nil
}

func hasBoundExecutable(command Command) bool {
	for key := range command.Bind {
		if strings.EqualFold(key, "PATH") || strings.EqualFold(key, "PATHEXT") {
			return true
		}
	}
	return len(command.Bind) > 0 && len(command.Exec) > 0 && strings.Contains(command.Exec[0], "${")
}
func checkManagedArguments(command Command, args, environment []string) *protocol.Error {
	if err := process.ValidateManaged(args, command.Directory, environment); err != nil {
		return err
	}
	if command.Ready != nil {
		return process.ValidateManaged(command.Ready.Exec, command.Directory, environment)
	}
	return nil
}
