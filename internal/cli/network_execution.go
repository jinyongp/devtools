package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/doctor"
	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/lifecycle"
	"github.com/jinyongp/devtools/internal/netops"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/proxy"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/tasks"
	"github.com/jinyongp/devtools/internal/values"
)

type networkCandidateFields struct {
	Ports                                      map[string]project.Port
	Proxies                                    map[string]project.Proxy
	Backed                                     map[string]bool
	SourceDigest                               string
	Alias                                      string
	DefaultID, DefaultGeneration, ActivationID string
	// ListenerIDs fixes the identity of each named listener this request may
	// create, so a replayed journal creates the same listener.
	ListenerIDs map[string][2]string
	SnapshotIDs map[string]string
	Routes      []string
	Disabled    []network.Activation
}

type foregroundNetworkRun struct {
	command              execution.Command
	confirmHostsRecovery func(context.Context, hosts.RecoveryStatus) *protocol.Error
	changed              bool
}

func (a *App) prepareProxyNetwork(ctx context.Context, p project.Context, names []string, originals []services.Record, overrides map[string]*string, streams IO, id string, selections ...map[string]string) (map[string]*network.ExecutionSnapshot, *protocol.Error) {
	return a.prepareNetwork(ctx, p, names, originals, overrides, streams, id, network.PrepareOn, true, selections...)
}

// prepareNetwork also supports mixed and route-free snapshots for new requests.
// Legacy preparation retains its exact journal input and per-command guards.
func (a *App) prepareNetwork(ctx context.Context, p project.Context, names []string, originals []services.Record, overrides map[string]*string, streams IO, id string, mode network.PreparationMode, legacy bool, selections ...map[string]string) (map[string]*network.ExecutionSnapshot, *protocol.Error) {
	return a.prepareNetworkForExecution(ctx, p, names, originals, overrides, streams, id, mode, legacy, nil, selections...)
}

func (a *App) prepareNetworkForExecution(ctx context.Context, p project.Context, names []string, originals []services.Record, overrides map[string]*string, streams IO, id string, mode network.PreparationMode, legacy bool, foreground *foregroundNetworkRun, selections ...map[string]string) (_ map[string]*network.ExecutionSnapshot, failure *protocol.Error) {
	defer progress.Begin(ctx, "Preparing project routes and service connections")()
	changed := false
	defer func() {
		if foreground != nil {
			foreground.changed = changed
		}
		if changed {
			protocol.WithEffects(failure, "partial")
		}
	}()
	m, e := a.proxyStore()
	if e != nil {
		return nil, e
	}
	hm, e := a.hostsManager(ctx, streams)
	if e != nil {
		return nil, e
	}
	changed, e = prepareInstalledNetwork(ctx, m, hm, id)
	if e != nil {
		return nil, e
	}
	directories, pathErr := a.currentPaths()
	if pathErr != nil {
		return nil, portFailure("io_error")
	}
	defaults, e := a.portDefaults()
	if e != nil {
		return nil, e
	}
	var bundleSelections map[string]string
	if len(selections) > 0 {
		bundleSelections = selections[0]
	}
	parent := process.CompleteEnvironment(os.Environ())
	launchMode := "managed"
	if foreground != nil {
		launchMode = "foreground"
	}
	input := struct {
		Action, Profile, Root string
		Names                 []string
		Overrides             map[string]*string
		Selections            map[string]string `json:"selections,omitempty"`
	}{"prepare-execution", p.Profile, p.Root, names, overrides, bundleSelections}
	var journalInput any = input
	if !legacy {
		journalInput = struct {
			Input any
			Mode  network.PreparationMode
		}{input, mode}
	}
	result, e := (netops.Store{Data: m.Data}).Apply(ctx, id, journalInput, []string{"project-network/" + p.Profile + "/" + p.Root}, func(j *netops.Journal) (any, *protocol.Error) {
		var fields networkCandidateFields
		present, e := j.Get("fields", &fields)
		if e != nil {
			return nil, e
		}
		selectedProxies := []string{}
		selectedServices := map[string]bool{}
		commands := []project.Command{}
		for _, name := range names {
			command, ok := p.Commands[name]
			if !ok {
				return nil, portFailure("command_not_found")
			}
			matched := false
			for _, service := range command.Serve {
				selectedServices[service] = true
				for _, route := range p.Proxies {
					if route.Port == service {
						matched = true
					}
				}
			}
			if legacy && (len(command.Serve) == 0 || !matched) {
				return nil, protocol.NewError("proxy_route_required", "--proxy requires a served service with a matching proxy declaration.", 3, map[string]any{"command": name})
			}
			commands = append(commands, command)
		}
		for name, definition := range p.Proxies {
			if selectedServices[definition.Port] {
				selectedProxies = append(selectedProxies, name)
			}
		}
		sort.Strings(selectedProxies)
		if !present {
			st, e := managerPortStore(m).Read()
			if e != nil {
				return nil, e
			}
			alias := ""
			instance := st.Find(p.Profile, "", p.Root)
			if instance != nil && instance.Alias != nil {
				alias = *instance.Alias
			}
			disabled := []network.Activation{}
			if mode == network.PrepareAuto && instance != nil {
				active := []string{}
				for _, name := range selectedProxies {
					ref := network.RouteRef{Scope: "project", Profile: p.Profile, InstanceID: instance.ID, Proxy: name}
					if activation := st.Activation(ref); activation != nil && activation.Mode == "disabled" {
						disabled = append(disabled, *activation)
					} else {
						active = append(active, name)
					}
				}
				selectedProxies = active
			}
			// ResolveNetwork's empty argument list means all routes. Here an empty
			// selection must not expand unrelated or explicitly disabled routes.
			resolved := project.ResolvedNetwork{Context: p, EnvironmentBacked: map[string]bool{}}
			resolved.SourceDigest, e = p.NetworkSources()
			if e != nil {
				return nil, e
			}
			if len(selectedProxies) > 0 {
				resolved, e = p.ResolveNetwork(os.Environ(), alias, selectedProxies...)
				if e != nil {
					return nil, e
				}
			}
			services := []string{}
			for service := range selectedServices {
				services = append(services, service)
			}
			if len(services) > 0 {
				resolved.Context, e = resolved.Context.ResolvePorts(os.Environ(), services)
				if e != nil {
					return nil, e
				}
			}
			fields = networkCandidateFields{Ports: map[string]project.Port{}, Proxies: map[string]project.Proxy{}, Backed: resolved.EnvironmentBacked, SourceDigest: resolved.SourceDigest, Alias: alias, DefaultID: tasks.ID(), DefaultGeneration: tasks.ID(), ActivationID: tasks.ID(), SnapshotIDs: map[string]string{}}
			fields.Routes, fields.Disabled = selectedProxies, disabled
			for service := range selectedServices {
				fields.Ports[service] = resolved.Context.Ports[service]
			}
			for _, name := range selectedProxies {
				fields.Proxies[name] = resolved.Context.Proxies[name]
				listener := network.ListenerName(resolved.Context.Proxies[name].Listener)
				if _, ok := fields.ListenerIDs[listener]; !ok && listener != network.DefaultListener {
					if fields.ListenerIDs == nil {
						fields.ListenerIDs = map[string][2]string{}
					}
					fields.ListenerIDs[listener] = [2]string{tasks.ID(), tasks.ID()}
				}
			}
			for _, name := range names {
				fields.SnapshotIDs[name] = tasks.ID()
			}
			if e := j.Set("fields", fields); e != nil {
				return nil, e
			}
		}
		if !legacy {
			selectedProxies = fields.Routes
		}
		source, e := p.NetworkSources()
		if e != nil {
			return nil, e
		}
		if source != fields.SourceDigest {
			return nil, portFailure("network_snapshot_changed")
		}
		for _, original := range originals {
			if legacy && !original.ProxyMode {
				return nil, protocol.NewError("process_conflict", "An existing execution uses a different network mode; stop it before starting with --proxy.", 3, map[string]any{"command": original.Command})
			}
		}
		var snapshots map[string]*network.ExecutionSnapshot
		prepared, e := j.Get("snapshots", &snapshots)
		if e != nil {
			return nil, e
		}
		if !prepared {
			resolvedProject := p
			resolvedProject.Ports = map[string]project.Port{}
			for name, definition := range p.Ports {
				resolvedProject.Ports[name] = definition
			}
			for name, definition := range fields.Ports {
				resolvedProject.Ports[name] = definition
			}
			states := map[string]*values.State{}
			effective := map[string]execution.Command{}
			invocations := map[string]execution.Prepared{}
			for _, name := range names {
				var command execution.Command
				if foreground != nil && foreground.command.Name == name {
					command = foreground.command
				} else {
					var e *protocol.Error
					command, e = execution.ResolveHostExecution(p, name, overrides[name], nil)
					if e != nil {
						return nil, e
					}
					if selected, ok := bundleSelections[name]; ok {
						command.Selection = selected
					}
				}
				command.Invocation.IsolatedRoot = directories.IsolatedRoot
				effective[name] = command
				if command.NeedsValues() {
					directory, e := a.dataDirectory()
					if e != nil {
						return nil, e
					}
					observed, e := values.CaptureCurrent(ctx, filepath.Dir(directory), p.Profile, command.Env, command.Inject, time.Now(), command.Selection)
					if observed != nil && observed.Metadata().PreparationChanged {
						changed = true
					}
					if e != nil {
						return nil, e
					}
					state := observed.StateCopy()
					observed.Destroy()
					if e := state.CheckEnv(command.Env); e != nil {
						return nil, e
					}
					states[name] = state
				}
			}
			snapshots = map[string]*network.ExecutionSnapshot{}
			var missing *execution.Prepared
			var createdListeners map[string]int
			_, allocated, e := managerPortStore(m).AllocateUnion(ctx, resolvedProject, commands, defaults, func(st *ports.State) *protocol.Error {
				instance := st.Find(p.Profile, "", p.Root)
				if instance == nil {
					return portFailure("instance_not_found")
				}
				alias := ""
				if instance.Alias != nil {
					alias = *instance.Alias
				}
				if alias != fields.Alias {
					return portFailure("network_snapshot_changed")
				}
				previous := append([]network.Activation{}, st.Network.Activations...)
				defer func() { st.Network.Activations = previous }()
				activations := append([]network.Activation{}, fields.Disabled...)
				for _, disabled := range fields.Disabled {
					if current := st.Activation(disabled.Route); current == nil || *current != disabled {
						return portFailure("network_snapshot_changed")
					}
				}
				listeners := map[string]string{}
				portNumbers := map[string]int{}
				for service := range selectedServices {
					assignment := st.Get(instance.ID, service)
					if assignment == nil {
						return portFailure("port_not_found")
					}
					portNumbers[service] = assignment.Port
				}
				for _, name := range selectedProxies {
					definition := p.Proxies[name]
					ref := network.RouteRef{Scope: "project", Profile: p.Profile, InstanceID: instance.ID, Proxy: name}
					current := st.Activation(ref)
					if mode == network.PrepareAuto && current != nil && current.Mode == "disabled" {
						return portFailure("network_snapshot_changed")
					}
					activation, e := proxy.BuildProjectActivation(st, ref, definition, fields.Proxies[name].Host, fields.SourceDigest, fields.Backed[name])
					if e != nil {
						return e
					}
					if !st.ActivationMatches(activation) {
						if e := st.SetActivation(activation); e != nil {
							return e
						}
					}
					activations = append(activations, activation)
					listeners[activation.Listener] = st.Listener(activation.Listener).Generation
				}
				for _, name := range names {
					command := effective[name]
					bind, e := st.Bind(p, p.Commands[name], command.Env, states[name])
					if e != nil {
						return e
					}
					prepared, e := execution.PrepareWithBindings(command, states[name], bind, launchMode)
					if e != nil {
						return e
					}
					if _, e := prepared.ResolveInvocation(prepared.Environment(parent), launchMode == "managed"); e != nil {
						if e.Code == "command_not_found" {
							missing = &prepared
						}
						return e
					}
					invocations[name] = prepared
					public := map[string]string{}
					for key, definition := range command.Bind {
						if definition.Template == nil {
							public[key] = bind[key]
						}
					}
					snapshots[name] = &network.ExecutionSnapshot{ID: fields.SnapshotIDs[name], InstanceID: instance.ID, Ports: portNumbers, Bindings: public, Activations: activations, Listeners: listeners, SourceDigest: fields.SourceDigest, IsolatedRoot: directories.IsolatedRoot}
				}
				return nil
			}, func(st *ports.State) (bool, *protocol.Error) {
				createdListeners = map[string]int{}
				created := false
				for _, name := range selectedProxies {
					listener := network.ListenerName(p.Proxies[name].Listener)
					id, generation := fields.DefaultID, fields.DefaultGeneration
					if listener != network.DefaultListener {
						identity, ok := fields.ListenerIDs[listener]
						if !ok {
							// Journals saved before named creation keep their original contract.
							continue
						}
						id, generation = identity[0], identity[1]
					}
					made, e := managerPortStore(m).EnsureListener(st, listener, id, generation, resolvedProject.Ports)
					if e != nil {
						return false, e
					}
					if made && listener != network.DefaultListener {
						createdListeners[listener], _, _ = st.ListenerPorts(listener)
					}
					created = created || made
				}
				return created, nil
			})
			if e != nil {
				if missing != nil {
					checks := missing.Checks(ctx, parent, true)
					if failure := doctor.FailureFor(checks, missing.Command.Diagnostic(launchMode)); failure != nil {
						return nil, failure
					}
				}
				return nil, e
			}
			changed = changed || allocated
			reportCreatedListeners(ctx, streams, createdListeners)
			for _, name := range names {
				prepared := invocations[name]
				checks := prepared.Checks(ctx, parent, true)
				if !execution.ChecksPassed(checks) {
					return nil, doctor.FailureFor(checks, prepared.Command.Diagnostic(launchMode))
				}
			}
			if e := j.Set("snapshots", snapshots); e != nil {
				return nil, e
			}
		}
		activations := []network.Activation{}
		if len(names) > 0 {
			activations = snapshots[names[0]].Activations
		}
		if foreground != nil && foreground.confirmHostsRecovery != nil {
			hm.ConfirmRecovery = func(ctx context.Context, status hosts.RecoveryStatus) *protocol.Error {
				if e := foreground.confirmHostsRecovery(ctx, status); e != nil {
					return e
				}
				source, e := p.NetworkSources()
				if e != nil {
					return e
				}
				if source != fields.SourceDigest {
					return portFailure("network_snapshot_changed")
				}
				return nil
			}
		}
		activated, e := m.ActivateProjectBatch(ctx, p, activations, hm, fields.ActivationID, mode == network.PrepareAuto)
		if e != nil {
			outcomes := []map[string]any{}
			effects := "none"
			if changed {
				effects = "partial"
			}
			if len(names) > 0 {
				services := make([]string, 0, len(snapshots[names[0]].Ports))
				for service := range snapshots[names[0]].Ports {
					services = append(services, service)
				}
				sort.Strings(services)
				for _, service := range services {
					outcomes = append(outcomes, map[string]any{"kind": "assignment", "name": service, "state": "committed"})
				}
			}
			for _, name := range names {
				outcomes = append(outcomes, map[string]any{"kind": "backend", "name": name, "state": "not_attempted", "changed": false})
			}
			return nil, protocol.WithOutcomes(e, effects, outcomes...)
		}
		changed = changed || activated
		return map[string]any{"snapshots": snapshots, "changed": true}, nil
	})
	if e != nil {
		return nil, e
	}
	encoded, _ := json.Marshal(result)
	var decoded struct {
		Snapshots map[string]*network.ExecutionSnapshot `json:"snapshots"`
	}
	if json.Unmarshal(encoded, &decoded) != nil {
		return nil, portFailure("invalid_storage")
	}
	if result.(map[string]any)["replayed"] == true && len(names) > 0 {
		if snapshot := decoded.Snapshots[names[0]]; snapshot != nil {
			for _, activation := range snapshot.Activations {
				if activation.Mode == "active" {
					if e := m.VerifyActivationPrepared(ctx, activation, hm); e != nil {
						return nil, e
					}
				}
			}
		}
	}
	return decoded.Snapshots, nil
}

func (a *App) applyNetworkSnapshot(command execution.Command, snapshot *network.ExecutionSnapshot) (execution.Command, *protocol.Error) {
	command.Network = snapshot
	dependencies, e := a.executionDependencies(command)
	if e != nil {
		return command, e
	}
	if e := execution.ValidateNetwork(command, dependencies); e != nil {
		return command, e
	}
	return command, nil
}

func networkSnapshotPath(data, id string) string {
	return filepath.Join(data, "processes", id, "network.json")
}

type lifecyclePreparation struct {
	Mode network.PreparationMode
	Plan netops.ExecutionPlan
}

func (a *App) networkLifecycle(manager *lifecycle.Manager, streams IO, preparation ...lifecyclePreparation) {
	manager.PrepareNetwork = func(ctx context.Context, request lifecycle.Request, originals []services.Record, id string) (map[string]*network.ExecutionSnapshot, *protocol.Error) {
		names := append([]string{}, request.Commands...)
		selected := []services.Record{}
		overrides := map[string]*string{}
		selections := map[string]string{}
		if request.Action == lifecycle.ActionRestart {
			names = []string{}
			byName := map[string]services.Record{}
			for _, record := range originals {
				byName[record.Command] = record
			}
			for _, name := range request.Commands {
				record, ok := byName[name]
				if !ok || !record.ProxyMode {
					continue
				}
				names = append(names, name)
				selected = append(selected, record)
				env := request.Env
				if env == nil {
					env = record.EnvOverride
				}
				overrides[name] = env
				bundle := request.Bundle
				if bundle == nil {
					bundle = record.BundleOverride
				}
				if bundle != nil {
					selections[name] = *bundle
				}
			}
		} else {
			selected = originals
			for _, name := range names {
				overrides[name] = request.Env
				if request.Bundle != nil {
					selections[name] = *request.Bundle
				}
			}
		}
		if len(preparation) > 0 {
			policy := preparation[0]
			if request.Action == lifecycle.ActionUp {
				names = policy.Plan.Commands
				for name, originalID := range policy.Plan.ReuseIDs {
					found := false
					for _, record := range originals {
						found = found || record.Command == name && record.ID == originalID
					}
					if !found {
						return nil, protocol.NewError("process_conflict", "The reused execution ended before this batch completed; use a new request UUID.", 3, nil)
					}
				}
				selected = nil
			}
			snapshots := map[string]*network.ExecutionSnapshot{}
			if len(names) > 0 {
				var e *protocol.Error
				snapshots, e = a.prepareNetwork(ctx, request.Project, names, selected, overrides, streams, id, policy.Mode, false, selections)
				if e != nil {
					return nil, e
				}
			}
			if request.Action == lifecycle.ActionUp {
				for name, snapshot := range policy.Plan.Reused {
					if snapshot != nil {
						snapshots[name] = snapshot
					}
				}
			}
			return snapshots, nil
		}
		return a.prepareProxyNetwork(ctx, request.Project, names, selected, overrides, streams, id, selections)
	}
	manager.SnapshotPreflight = a.preflightSelectedNetworkSnapshot
}

func (a *App) preflightNetworkSnapshot(ctx context.Context, p project.Context, name string, env *string, snapshot *network.ExecutionSnapshot, beforeStop bool) *protocol.Error {
	return a.preflightSelectedNetworkSnapshot(ctx, p, name, env, snapshot, beforeStop, nil)
}
func (a *App) preflightSelectedNetworkSnapshot(ctx context.Context, p project.Context, name string, env *string, snapshot *network.ExecutionSnapshot, beforeStop bool, bundle *string) *protocol.Error {
	current, e := a.resolveStoredProject(p.Root, "")
	if e != nil {
		return e
	}
	if current.Root != p.Root || current.Profile != p.Profile {
		return portFailure("instance_conflict")
	}
	command, e := execution.ResolveHostExecution(current, name, env, nil)
	if e != nil {
		return e
	}
	if bundle != nil {
		command.Selection = *bundle
	}
	command, e = a.applyNetworkSnapshot(command, snapshot)
	if e != nil {
		return e
	}
	dependencies, e := a.executionDependencies(command)
	if e != nil {
		return e
	}
	if beforeStop {
		return execution.Validate(ctx, command, dependencies, os.Environ())
	}
	return execution.Preflight(ctx, command, dependencies, os.Environ())
}

// routeUp activates a route and reports a listener that the activation created.
func routeUp(ctx context.Context, streams IO, m proxy.Manager, ref network.RouteRef, p project.Context, parent []string, hm hosts.Manager, id string) (any, *protocol.Error) {
	store := managerPortStore(m)
	before, e := store.Read()
	if e != nil {
		return nil, e
	}
	result, e := m.RouteUp(ctx, ref, p, parent, hm, id)
	if e != nil {
		return result, e
	}
	if after, e := store.Read(); e == nil && after.Network != nil {
		created := map[string]int{}
		for _, l := range after.Network.Listeners {
			if l.Name != network.DefaultListener && before.Listener(l.Name) == nil {
				created[l.Name], _, _ = after.ListenerPorts(l.Name)
			}
		}
		reportCreatedListeners(ctx, streams, created)
	}
	return result, nil
}

// reportCreatedListeners tells a terminal reader once where an automatically
// created listener serves. Machine output already exposes it through proxy status.
func reportCreatedListeners(ctx context.Context, streams IO, created map[string]int) {
	response, _ := ctx.Value(responseContextKey{}).(responseContext)
	if len(created) == 0 || response.agent || response.format == presentation.FormatJSON || streams.Err == nil {
		return
	}
	names := make([]string, 0, len(created))
	for name := range created {
		names = append(names, name)
	}
	sort.Strings(names)
	defer progress.Suspend(ctx)()
	for _, name := range names {
		fmt.Fprintf(streams.Err, "Created listener %q at http://127.0.0.1:%d.\n", name, created[name])
	}
}
