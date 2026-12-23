package cli

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/composeadapter"
	"github.com/jinyongp/devtools/internal/dockerctl"
	"github.com/jinyongp/devtools/internal/dockerlaunch"
	"github.com/jinyongp/devtools/internal/dockermode"
	"github.com/jinyongp/devtools/internal/dockerspec"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/vault"
)

// inputChoice is the --env and --bundle a user gave for the named commands.
type inputChoice struct {
	env, bundle *string
	// inject is set by an explicit --env, which injects the values even of
	// a command that does not declare it, as on the host.
	inject bool
}

func dockerInputChoice(request Request) inputChoice {
	var choice inputChoice
	if _, ok := request.OptionOffsets["env"]; ok {
		env := request.Options["env"]
		choice.env, choice.inject = &env, true
	}
	if _, ok := request.OptionOffsets["bundle"]; ok {
		bundle := request.Options["bundle"]
		choice.bundle = &bundle
	}
	return choice
}

// withDockerInputs completes a start or run request with the values it
// delivers.
func (a *App) withDockerInputs(ctx context.Context, p project.Context, names []string, choice inputChoice) func(string, *dockermode.Request) *protocol.Error {
	return func(composeProject string, call *dockermode.Request) *protocol.Error {
		inputs, e := a.dockerInputs(ctx, p, composeProject, names, choice)
		if e != nil {
			return e
		}
		call.Inputs = inputs
		return nil
	}
}

// dockerInputs prepares the values of the named commands and of the
// services they depend on, for those that receive values. Nothing is
// prepared, and the vault need not be unlocked, when none does. A missing
// value stops the request before the control service starts anything.
func (a *App) dockerInputs(ctx context.Context, p project.Context, composeProject string, names []string, choice inputChoice) (map[string]dockerlaunch.Input, *protocol.Error) {
	snapshot, condition := dockermode.ReadProject(ctx, a.composeRunner(), p.Root, composeProject, dockerGuide(composeProject))
	if condition != nil {
		return nil, dockerConditionError(*condition, "")
	}
	targets, err := composeadapter.Select(snapshot.Config, names)
	if err != nil {
		return nil, argumentError(err.Error()+".", "command")
	}
	services := map[string]string{}
	for service, command := range targets {
		services[command] = service
	}
	requested := map[string]bool{}
	var order []string
	seen := map[string]bool{}
	var visit func(service string)
	visit = func(service string) {
		if seen[service] {
			return
		}
		seen[service] = true
		command, ok := targets[service]
		if !ok {
			return
		}
		spec, _ := snapshot.Model.Spec(snapshot.Config, command, dockerspec.KindService)
		for _, dep := range spec.DependsOn {
			visit(dep.Service)
		}
		order = append(order, service)
	}
	for _, name := range names {
		if service, ok := services[name]; ok {
			requested[service] = true
			visit(service)
		}
	}
	profiles, e := a.dataDirectory()
	if e != nil {
		return nil, e
	}
	root := maintenance.Root(profiles)
	var urls map[string]string
	inputs := map[string]dockerlaunch.Input{}
	total := 0
	for _, service := range order {
		command := targets[service]
		spec, rejections := snapshot.Model.Spec(snapshot.Config, command, dockerspec.KindService)
		forced := requested[service] && choice.inject && !spec.Values.Inject
		spec.Values.Inject = spec.Values.Inject || forced
		if len(rejections) > 0 || !spec.NeedsInput() {
			// The control service reports a rejected service itself.
			continue
		}
		env, selection := spec.Values.Env, spec.Values.Bundle
		var args []string
		if requested[service] {
			if choice.env != nil {
				env = *choice.env
				args = append(args, "--env", env)
			}
			if choice.bundle != nil {
				selection = *choice.bundle
				args = append(args, "--bundle", selection)
			}
		}
		for _, binding := range spec.Values.Bind {
			if binding.Proxy == "" || urls != nil {
				continue
			}
			ingress, e := a.dockerAddresses(ctx, p)
			if e != nil {
				return nil, e
			}
			urls = map[string]string{}
			for _, proxy := range ingress.Proxies {
				urls[proxy.Name] = proxy.URL
			}
		}
		// The project's own requirements apply to every command, as on the
		// host.
		definition := snapshot.Config.Commands[command]
		definition.Requirements = snapshot.Config.Requirements.Merge(definition.Requirements)
		in, e := prepareDockerInput(ctx, dockerGuide(composeProject), root, p.Profile, command, env, selection, spec, definition, urls)
		in.Select = dockerlaunch.Selection{Env: env, Bundle: selection, Args: args, Inject: forced}
		if e != nil {
			return nil, e
		}
		if err := dockerctl.CheckInput(service, in); err != nil {
			return nil, protocol.NewError("input_too_large", err.Error()+".", 3, nil)
		}
		inputs[service] = in
		total += in.Encoded()
	}
	if total > dockermode.MaxInputs {
		return nil, protocol.NewError("input_too_large", fmt.Sprintf("The values of the services this request may start take %d bytes, more than the %d one request carries; start them one at a time.", total, dockermode.MaxInputs), 3, nil)
	}
	return inputs, nil
}

// valueSource names, without the value, the stored value a key resolved to
// in the snapshot: its identity and version.
func valueSource(slots []vault.SlotReference, key string) string {
	for _, slot := range slots {
		if slot.Name == key {
			return slot.ValueID + "@" + slot.Version
		}
	}
	return ""
}

// storedOutside reports whether the profile holds a value that a bundle
// selection left out.
func storedOutside(ctx context.Context, root, profile, env, kind, key string) bool {
	snapshot, e := values.CaptureCurrent(ctx, root, profile, env, true, time.Now(), "all")
	if e != nil {
		return false
	}
	defer snapshot.Destroy()
	state := snapshot.StateCopy()
	if state == nil {
		return false
	}
	want := values.Variable
	if kind == "secret" {
		want = values.Secret
	}
	listed, e := state.List(want, env)
	if e != nil {
		return false
	}
	for _, item := range listed {
		if item.Key == key {
			return true
		}
	}
	return false
}

// prepareDockerInput reads one service's values from the profile as the
// host launcher would select them, and adds its Compose secret files and its
// bindings, which urls gives the public proxy addresses for. guide starts
// the host command that stores a missing value.
func prepareDockerInput(ctx context.Context, guide []string, root, profile, command, env, selection string, spec dockerspec.Spec, definition project.Command, urls map[string]string) (dockerlaunch.Input, *protocol.Error) {
	required := definition.Requirements
	snapshot, e := values.CaptureCurrent(ctx, root, profile, env, true, time.Now(), selection)
	if e != nil {
		if e.Code == vault.ErrLocked.Error() {
			// The vault is the devtools service's: name a command the host
			// can run.
			remedy := protocol.Action{Argv: append(slices.Clone(guide), "vault", "unlock"), Message: "Unlock the vault, then run this command again.", Effect: "system_write", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
			e = protocol.NewError(e.Code, e.Message, 3, map[string]any{"remedies": []protocol.Remedy{remedy}})
		}
		return dockerlaunch.Input{}, e
	}
	defer snapshot.Destroy()
	state := snapshot.StateCopy()
	if state == nil {
		return dockerlaunch.Input{}, protocol.NewError("storage_error", "The value snapshot is empty.", 1, nil)
	}
	if e := state.CheckEnv(env); e != nil {
		return dockerlaunch.Input{}, e
	}
	all, e := state.Environment(env)
	if e != nil {
		return dockerlaunch.Input{}, e
	}
	secretKeys := map[string]bool{}
	listed, e := state.List(values.Secret, env)
	if e != nil {
		return dockerlaunch.Input{}, e
	}
	for _, item := range listed {
		secretKeys[item.Key] = true
	}
	missing := func(kind, key string) *protocol.Error {
		if selection != "" && selection != "all" && storedOutside(ctx, root, profile, env, kind, key) {
			remedy := protocol.Action{Argv: append(slices.Clone(guide), "bundle", "list"), Message: "Add " + key + " to the bundle with `bundle set`, or select one that holds it.", Effect: "read", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
			return protocol.NewError("value_missing", command+" needs "+kind+" "+key+", which profile "+profile+" holds but value selection "+selection+" leaves out.", 3, map[string]any{"reason": "outside_selection", "target": map[string]any{"kind": kind, "name": key, "command": command}, "remedies": []protocol.Remedy{remedy}})
		}
		argv := append(slices.Clone(guide), kind, "set", key)
		if env != "" {
			argv = append(argv, "--env", env)
		}
		if kind == "secret" {
			argv = append(argv, "--stdin")
		}
		message := command + " needs " + kind + " " + key + ", which profile " + profile + " does not hold"
		if env != "" {
			message += " for env " + env
		}
		remedy := protocol.Action{Argv: argv, Message: "Store the value, then run this command again.", Effect: "value_write", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
		return protocol.NewError("value_missing", message+".", 3, map[string]any{"target": map[string]any{"kind": kind, "name": key, "command": command}, "remedies": []protocol.Remedy{remedy}})
	}
	for _, key := range required.Vars {
		if _, ok := all[key]; !ok {
			return dockerlaunch.Input{}, missing("var", key)
		}
	}
	for _, key := range required.Secs {
		if _, ok := all[key]; !ok {
			return dockerlaunch.Input{}, missing("secret", key)
		}
	}
	in := dockerlaunch.Input{}
	patterns := map[string]bool{}
	delivered := values.InputSpec{Selection: selection, Inject: spec.Values.Inject}
	bound, e := ports.BindURLs(definition, urls, env, state)
	if e != nil {
		return dockerlaunch.Input{}, e
	}
	for key, value := range bound {
		in.Env = append(in.Env, key+"="+value)
		delivered.Shadowed = append(delivered.Shadowed, key)
		if binding := definition.Bind[key]; binding.Template != nil {
			_, _ = project.Expand(*binding.Template, func(ref string) (string, bool) {
				if name, ok := strings.CutPrefix(ref, "var."); ok {
					delivered.Bindings = append(delivered.Bindings, name)
				}
				return "", true
			})
		} else {
			if in.Proxies == nil {
				in.Proxies = map[string]string{}
			}
			in.Proxies[binding.Proxy] = value
		}
	}
	if spec.Values.Inject {
		for key, value := range all {
			if _, replaced := bound[key]; replaced {
				continue
			}
			in.Env = append(in.Env, key+"="+value)
			if secretKeys[key] && value != "" {
				patterns[value] = true
			}
		}
	}
	sort.Strings(in.Env)
	for _, secret := range spec.Secrets {
		value, ok := all[secret.Vault]
		if !ok || !secretKeys[secret.Vault] {
			return dockerlaunch.Input{}, missing("secret", secret.Vault)
		}
		file := dockerlaunch.File{Target: secret.Target, UID: dockerlaunch.Inherit, GID: dockerlaunch.Inherit, Mode: secret.Mode, Content: []byte(value)}
		if secret.UID != "" {
			file.UID, _ = strconv.Atoi(secret.UID)
		}
		if secret.GID != "" {
			file.GID, _ = strconv.Atoi(secret.GID)
		}
		in.Files = append(in.Files, file)
		delivered.Bindings = append(delivered.Bindings, secret.Vault)
		if source := valueSource(snapshot.Metadata().Slots, secret.Vault); source != "" {
			if in.Sources == nil {
				in.Sources = map[string]string{}
			}
			in.Sources[secret.Name] = source
		}
		if value != "" {
			patterns[value] = true
		}
	}
	for value := range patterns {
		in.Patterns = append(in.Patterns, []byte(value))
		// A program that reads the file or the variable usually drops the
		// line end a value was stored with.
		if line := strings.TrimRight(value, "\r\n"); line != "" && !patterns[line] {
			in.Patterns = append(in.Patterns, []byte(line))
		}
	}
	version, err := values.NewInputVersion(snapshot.Metadata(), env, delivered)
	if err != nil {
		return dockerlaunch.Input{}, values.VaultError(ctx, err)
	}
	if version != nil {
		in.Version = version.Identity.Revision
	}
	return in, nil
}
