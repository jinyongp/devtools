package cli

import (
	"context"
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
		Output: object(map[string]any{
			"profile": stringSchema(), "env": stringSchema(), "provider": stringSchema(), "remote": remoteSchema(),
			"link_created": boolSchema(), "dry_run": boolSchema(), "applicable": boolSchema(), "changed": boolSchema(),
			"items": arraySchema(object(map[string]any{
				"key": stringSchema(), "kind": map[string]any{"enum": []values.Kind{values.Variable, values.Secret}},
				"state":  map[string]any{"enum": []valuesync.State{valuesync.VaultOnly, valuesync.RemoteOnly, valuesync.SameName, valuesync.InSync, valuesync.VaultChanged, valuesync.RemoteChanged, valuesync.Conflict, valuesync.RemoteDeleted, valuesync.VaultDeleted, valuesync.Unknown}},
				"action": map[string]any{"enum": []valuesync.Action{valuesync.Add, valuesync.Update, valuesync.Share, valuesync.Unchanged, valuesync.Stop, valuesync.Skip}},
				"reason": map[string]any{"enum": []valuesync.Reason{valuesync.InvalidName, valuesync.InvalidValue, valuesync.ValueHidden}},
			}, "key", "kind", "state", "action")),
			"warnings": warningsSchema(), "next_actions": arraySchema(remedySchema()),
		}, "profile", "env", "provider", "remote", "link_created", "dry_run", "applicable", "changed", "items", "next_actions"),
		Run: a.pullValues,
	})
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
	provider valuesync.Source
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
		links, failure := v.store.LinkSummaries(ctx)
		if failure != nil {
			return v, failure
		}
		for i, link := range links {
			if i > 0 && link.Provider != name {
				name = ""
				break
			}
			name = link.Provider
		}
	}
	for _, provider := range a.valueProviders {
		if provider.Name() == name {
			v.provider = provider
			return v, nil
		}
	}
	return v, protocol.NewError("invalid_argument", "Required argument provider is missing.", 2, map[string]any{"phase": "parse", "reason": "missing_argument", "field": "provider",
		"remedies": []protocol.Remedy{{Argv: []string{"devtools", "help", "values", command}, RequiredInputs: []string{}, Message: "Inspect this command's accepted inputs and examples.", Effect: "read"}}})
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

func (a *App) pullValues(ctx context.Context, _ IO, request Request) (any, *protocol.Error) {
	v, failure := a.valueSync(ctx, "pull", request)
	if failure != nil {
		return nil, failure
	}
	preview := request.Options["dry-run"] == "true"
	result, err := valuetransfer.Pull(ctx, v.store, v.provider, valuetransfer.PullRequest{
		Env: request.Options["env"], Place: v.place, Preview: preview,
		Keys: request.ListOptions["key"], All: request.Options["all"] == "true", Overwrite: request.Options["overwrite"] == "true",
		Variables: request.ListOptions["var"], Declared: a.declaredVariables(v.store.Profile),
	})
	if err != nil {
		return nil, v.failure(err)
	}
	out := map[string]any{
		"profile": v.store.Profile, "env": request.Options["env"], "provider": v.provider.Name(), "remote": result.Remote,
		"link_created": result.LinkCreated, "dry_run": preview, "applicable": result.Applicable, "changed": result.Changed,
		"items": result.Items, "next_actions": v.pullActions(result, preview),
	}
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

func (v valueSync) pullActions(result valuetransfer.Result, preview bool) []protocol.Remedy {
	actions := []protocol.Remedy{}
	add := func(message, effect string, argv []string) {
		actions = append(actions, protocol.LocalAction(argv, nil, message, effect).Remedy(v.store.Invocation))
	}
	if !result.Applicable {
		return v.conflictActions(result.Items)
	}
	pending, unshared := false, false
	for _, item := range result.Items {
		pending = pending || item.Action != valuesync.Unchanged && item.Action != valuesync.Skip
		unshared = unshared || item.State == valuesync.SameName && item.Action == valuesync.Unchanged
	}
	if preview && pending {
		add("Apply this pull.", "value_write", v.argv("pull", true, v.selection()...))
	}
	if unshared {
		// A preview saves no link, so its follow-up still has to name the place.
		add("Preview sharing the keys that exist on both sides.", "read", v.argv("pull", preview, "--all", "--dry-run"))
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
