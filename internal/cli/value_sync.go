package cli

import (
	"context"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/valuetransfer"
)

func (a *App) registerValueSync() {
	a.commands = append(a.commands, Command{
		Name:        "values pull",
		Description: "Copy values from an external provider into the vault. New keys default to secret. Return metadata only.",
		Arguments:   []Argument{a.providerArgument()},
		Options: slices.Concat(profileOptions(true), []Option{
			{Name: "key", Repeatable: true, Pattern: values.KeyPattern, Completion: completeValueKey, Description: "Pull and share this key; repeat for each key. Omission pulls shared keys and keys that only the provider has."},
			{Name: "all", Boolean: true, Description: "Pull and share every key that the provider has."},
			{Name: "overwrite", Boolean: true, Description: "Replace different vault values of the selected keys. Requires --key or --all."},
			{Name: "var", Repeatable: true, Pattern: values.KeyPattern, Description: "Store a new key as a variable; repeat for each public key. Keys that a command declares under vars need no option. Existing kinds are preserved."},
			{Name: "dry-run", Boolean: true, Description: "Preview the changes and conflicts without saving values or the link."},
		}, remoteOptions()),
		Output: func() map[string]any {
			return transferSchema(map[string]any{"warnings": warningsSchema()}, nil, valuesync.InvalidName, valuesync.InvalidValue, valuesync.ValueHidden)
		},
		Run: a.pullValues,
	}, Command{
		Name:        "values push",
		Description: "Copy values from the vault to an external provider. Without options, only shared keys that changed in the vault are sent. Return metadata only.",
		Arguments:   []Argument{a.providerArgument()},
		Options: slices.Concat(profileOptions(true), []Option{
			{Name: "key", Repeatable: true, Pattern: values.KeyPattern, Completion: completeValueKey, Description: "Push and share this key; repeat for each key."},
			{Name: "all", Boolean: true, Description: "Push and share every key of the environment."},
			{Name: "delete", Repeatable: true, Pattern: values.KeyPattern, Completion: completeRemovedKey, Description: "Delete this shared key from the provider after it was removed from the vault; repeat for each key."},
			{Name: "overwrite", Boolean: true, Description: "Replace or delete provider values that differ or changed. Requires --key, --all or --delete."},
			{Name: "dry-run", Boolean: true, Description: "Preview the changes and conflicts without changing the provider or saving the link."},
		}, remoteOptions()),
		Output: func() map[string]any {
			return transferSchema(nil, []valuesync.Action{valuesync.Delete}, valuesync.EmptyValue, valuesync.OuterWhitespace, valuesync.Reference, valuesync.RemoteReference, valuesync.Imported, valuesync.Expired, valuesync.ValueHidden)
		},
		Run: a.pushValues,
	})
}

// transferSchema describes the result of a pull or push. Reasons are those of
// a skipped key.
func transferSchema(extra map[string]any, actions []valuesync.Action, reasons ...valuesync.Reason) map[string]any {
	fields := map[string]any{
		"profile": stringSchema(), "env": stringSchema(), "provider": stringSchema(), "remote": remoteSchema(),
		"link_created": boolSchema(), "dry_run": boolSchema(), "applicable": boolSchema(), "changed": boolSchema(),
		"items": arraySchema(object(map[string]any{
			"key": stringSchema(), "kind": map[string]any{"enum": []values.Kind{values.Variable, values.Secret}},
			"state":  map[string]any{"enum": []valuesync.State{valuesync.VaultOnly, valuesync.RemoteOnly, valuesync.SameName, valuesync.InSync, valuesync.VaultChanged, valuesync.RemoteChanged, valuesync.Conflict, valuesync.RemoteDeleted, valuesync.VaultDeleted, valuesync.Unknown}},
			"action": map[string]any{"enum": append([]valuesync.Action{valuesync.Add, valuesync.Update, valuesync.Share, valuesync.Unchanged, valuesync.Stop, valuesync.Skip}, actions...)},
			"reason": map[string]any{"enum": reasons},
		}, "key", "kind", "state", "action")),
		"next_actions": arraySchema(remedySchema()),
	}
	maps.Copy(fields, extra)
	return object(fields, "profile", "env", "provider", "remote", "link_created", "dry_run", "applicable", "changed", "items", "next_actions")
}

func (a *App) providerArgument() Argument {
	names := []string{}
	for _, provider := range a.valueProviders {
		names = append(names, provider.Name())
	}
	return Argument{Name: "provider", Pattern: "^(" + strings.Join(names, "|") + ")$"}
}

// remoteOptions choose the place at the provider. They are needed only until
// the environment is linked.
func remoteOptions() []Option {
	return []Option{
		{Name: "remote-project", MinLength: 1, Description: "Provider project to link: its slug or ID."},
		{Name: "remote-env", MinLength: 1, Description: "Provider environment to link. --env selects the Devtools env."},
		{Name: "remote-path", Pattern: "^/", Description: "Provider folder to link; defaults to /."},
		{Name: "remote-host", Pattern: "^https?://[^/]", Description: "Provider server to link; defaults to the server of the current sign-in."},
	}
}

func remoteSchema() map[string]any {
	return object(map[string]any{"host": stringSchema(), "project_id": stringSchema(), "project": stringSchema(), "name": stringSchema(), "env": stringSchema(), "path": stringSchema()}, "host", "project_id", "project", "name", "env", "path")
}

// valueSync is one invocation of a command that talks to a provider.
type valueSync struct {
	command  string // the last word of the command name
	request  Request
	store    values.ModernStore
	provider valuesync.Provider
	place    valuetransfer.Place
}

func (a *App) valueSync(ctx context.Context, command string, request Request) (valueSync, *protocol.Error) {
	v := valueSync{command: command, request: request}
	var failure *protocol.Error
	if v.place, failure = remotePlace(request.Options); failure != nil {
		return v, failure
	}
	if v.store, failure = a.store(request.Options); failure != nil {
		return v, failure
	}
	name := ""
	if len(request.Args) > 0 {
		name = request.Args[0]
	} else {
		// One linked provider needs no name. More than one would be a guess.
		outline, failure := v.store.OutlineSync(ctx, request.Options["env"])
		if command == "unlink" && values.LinksUnreadable(failure) {
			// Unlinking removes the whole record, so any provider will do.
			name, failure = a.valueProviders[0].Name(), nil
		}
		if failure != nil {
			return v, failure
		}
		for i, link := range outline.Links {
			if i > 0 && link.Provider != name {
				name = ""
				break
			}
			name = link.Provider
		}
	}
	if v.provider = a.provider(name); v.provider != nil {
		return v, nil
	}
	return v, protocol.NewError("invalid_argument", "Required argument provider is missing.", 2, map[string]any{"phase": "parse", "reason": "missing_argument", "field": "provider",
		"remedies": []protocol.Remedy{{Argv: []string{"devtools", "help", "values", command}, RequiredInputs: []string{}, Message: "Inspect this command's accepted inputs and examples.", Effect: "read"}}})
}

func (a *App) provider(name string) valuesync.Provider {
	for _, provider := range a.valueProviders {
		if provider.Name() == name {
			return provider
		}
	}
	return nil
}

func remotePlace(options map[string]string) (valuetransfer.Place, *protocol.Error) {
	place := valuetransfer.Place{Project: options["remote-project"], Env: options["remote-env"]}
	if host := options["remote-host"]; host != "" {
		parsed, err := url.Parse(host)
		if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return place, argumentError("Use a server address such as https://infisical.example.com.", "remote-host")
		}
		place.Host = strings.TrimRight(host, "/")
	}
	if folder := options["remote-path"]; folder != "" {
		place.Path = path.Clean(folder)
	}
	return place, nil
}

func (a *App) pullValues(ctx context.Context, streams IO, request Request) (any, *protocol.Error) {
	v, failure := a.valueSync(ctx, "pull", request)
	if failure != nil {
		return nil, failure
	}
	preview := request.Options["dry-run"] == "true"
	result, err := valuetransfer.Pull(ctx, v.store, v.provider, valuetransfer.PullRequest{
		Env: request.Options["env"], Place: v.place, Preview: preview,
		Keys: request.ListOptions["key"], All: request.Options["all"] == "true", Overwrite: request.Options["overwrite"] == "true",
		Variables: request.ListOptions["var"], Declared: a.declaredVariables(v.store.Profile), Guide: v.guide(streams, false),
	})
	if err != nil {
		return nil, v.failure(err)
	}
	out := v.result(result, preview, v.pullActions(result, preview))
	var added []values.ImportItem
	for _, item := range result.Items {
		if item.Action == valuesync.Add {
			added = append(added, values.ImportItem{Key: item.Key, Kind: item.Kind})
		}
	}
	if warnings := values.ImportWarnings(added); len(warnings) > 0 {
		out["warnings"] = warnings
	}
	return out, nil
}

func (v valueSync) result(result valuetransfer.Result, preview bool, actions []protocol.Remedy) map[string]any {
	return map[string]any{
		"profile": v.store.Profile, "env": v.request.Options["env"], "provider": v.provider.Name(), "remote": result.Remote,
		"link_created": result.LinkCreated, "dry_run": preview, "applicable": result.Applicable, "changed": result.Changed,
		"items": result.Items, "next_actions": actions,
	}
}

func (a *App) pushValues(ctx context.Context, streams IO, request Request) (any, *protocol.Error) {
	v, failure := a.valueSync(ctx, "push", request)
	if failure != nil {
		return nil, failure
	}
	preview := request.Options["dry-run"] == "true"
	result, err := valuetransfer.Push(ctx, v.store, v.provider, valuetransfer.PushRequest{
		Env: request.Options["env"], Place: v.place, Preview: preview, Delete: request.ListOptions["delete"],
		Keys: request.ListOptions["key"], All: request.Options["all"] == "true", Overwrite: request.Options["overwrite"] == "true",
		Guide: v.guide(streams, !preview), // a preview creates nothing
	})
	if err != nil {
		return nil, v.failure(err)
	}
	return v.result(result, preview, v.pushActions(result, preview)), nil
}

func (v valueSync) pushActions(result valuetransfer.Result, preview bool) []protocol.Remedy {
	if !result.Applicable {
		return v.conflictActions(result.Items)
	}
	actions := []protocol.Remedy{}
	pending, private, shared := false, false, false
	var deleted []string
	for _, item := range result.Items {
		switch {
		case item.Action != valuesync.Unchanged && item.Action != valuesync.Skip:
			pending = true
		case item.State == valuesync.VaultOnly || item.State == valuesync.SameName:
			private = true
		case item.State != valuesync.RemoteOnly:
			shared = true
		}
		if item.State == valuesync.VaultDeleted && item.Action == valuesync.Unchanged {
			deleted = append(deleted, "--delete", item.Key)
		}
	}
	if preview && pending {
		actions = append(actions, v.local("Apply this push.", "value_write", v.argv("push", true, v.selection()...)))
	}
	if private && !pending && !shared {
		// A preview saves no link, so its follow-up still has to name the place.
		actions = append(actions, v.local("Preview sharing every key, or name each one with --key.", "read", v.argv("push", preview, "--all", "--dry-run")))
	}
	if deleted != nil {
		actions = append(actions, v.local("Preview deleting them from "+v.provider.Title()+", or bring them back with values pull --key.", "read", v.argv("push", false, append(deleted, "--dry-run")...)))
	}
	return actions
}

func (v valueSync) pullActions(result valuetransfer.Result, preview bool) []protocol.Remedy {
	if !result.Applicable {
		return v.conflictActions(result.Items)
	}
	actions := []protocol.Remedy{}
	pending, unshared := false, false
	var deleted []string
	kinds := map[string]bool{}
	for _, item := range result.Items {
		pending = pending || item.Action != valuesync.Unchanged && item.Action != valuesync.Skip
		unshared = unshared || item.State == valuesync.SameName && item.Action == valuesync.Unchanged
		if item.State == valuesync.RemoteDeleted && item.Action == valuesync.Unchanged {
			deleted = append(deleted, "--key", item.Key)
			kinds[string(item.Kind)+" unset"] = true
		}
	}
	if preview && pending {
		actions = append(actions, v.local("Apply this pull.", "value_write", v.argv("pull", true, v.selection()...)))
	}
	if unshared {
		// A preview saves no link, so its follow-up still has to name the place.
		actions = append(actions, v.local("Preview sharing the keys that exist on both sides.", "read", v.argv("pull", preview, "--all", "--dry-run")))
	}
	if deleted != nil {
		actions = append(actions, v.local("Put the deleted keys back in "+v.provider.Title()+", or remove them from the vault with "+strings.Join(slices.Sorted(maps.Keys(kinds)), " and ")+".", "value_write", v.argv("push", false, deleted...)))
	}
	return actions
}

// declaredVariables returns the keys that a command of this project requires
// as variables. Storing them as secrets would stop that command.
func (a *App) declaredVariables(profile string) map[string]bool {
	p, failure := a.resolveStoredProject(".", "")
	if failure != nil || p.Profile != profile {
		return nil
	}
	declared, secret := map[string]bool{}, map[string]bool{}
	collect := func(vars, secs []string) {
		for _, key := range vars {
			declared[key] = true
		}
		for _, key := range secs {
			secret[key] = true
		}
	}
	collect(p.Requirements.Vars, p.Requirements.Secs)
	for _, command := range p.Commands {
		collect(command.Requirements.Vars, command.Requirements.Secs)
	}
	for key := range secret {
		delete(declared, key)
	}
	return declared
}

// argv builds a follow-up command for the same profile and environment. Placed
// commands also repeat the choice of a remote that is not linked yet.
func (v valueSync) argv(command string, placed bool, extra ...string) []string {
	argv := []string{"devtools", "values", command, v.provider.Name()}
	names := []string{"profile", "env"}
	if placed {
		names = append(names, "remote-project", "remote-env", "remote-path", "remote-host")
	}
	for _, name := range names {
		if value := v.request.Options[name]; value != "" {
			argv = append(argv, "--"+name, value)
		}
	}
	return append(argv, extra...)
}

// selection repeats what this invocation chose, except for a preview.
func (v valueSync) selection() []string {
	argv := []string{}
	for _, name := range []string{"key", "delete"} {
		for _, key := range v.request.ListOptions[name] {
			argv = append(argv, "--"+name, key)
		}
	}
	for _, name := range []string{"all", "overwrite"} {
		if v.request.Options[name] == "true" {
			argv = append(argv, "--"+name)
		}
	}
	for _, key := range v.request.ListOptions["var"] {
		argv = append(argv, "--var", key)
	}
	return argv
}
