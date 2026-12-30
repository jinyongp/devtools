package cli

import (
	"context"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/valuetransfer"
)

func (a *App) registerValueLinks() {
	kind := func() map[string]any { return map[string]any{"enum": []values.Kind{values.Variable, values.Secret}} }
	statusOptions := profileOptions(true)
	statusOptions[1].Description = "Existing env; omission shows every linked env."
	a.commands = append(a.commands, Command{
		Name:        "values status",
		Description: "Show linked providers and which shared keys changed in the vault since the last sync. The provider is not contacted.",
		Arguments:   []Argument{a.providerArgument()},
		Options:     statusOptions,
		Output: func() map[string]any {
			return object(map[string]any{
				"profile": stringSchema(), "complete": boolSchema(),
				"items": arraySchema(object(map[string]any{
					"provider": stringSchema(), "env": stringSchema(), "remote": remoteSchema(), "last_synced_at": map[string]any{"type": "string", "format": "date-time"},
					"keys": arraySchema(object(map[string]any{
						"key": stringSchema(), "kind": kind(),
						"state": map[string]any{"enum": []valuesync.State{valuesync.VaultOnly, valuesync.NoChange, valuesync.VaultChanged, valuesync.VaultDeleted, valuesync.Unknown}},
					}, "key", "kind", "state")),
				}, "provider", "env", "remote", "last_synced_at", "keys")),
				"next_actions": arraySchema(remedySchema()),
			}, "profile", "complete", "items", "next_actions")
		},
		Run: a.syncStatus,
	}, Command{
		Name:        "values unlink",
		Description: "Forget the link to a provider, or stop sharing selected keys. Values in the vault and at the provider are kept.",
		Arguments:   []Argument{a.providerArgument()},
		Options: append(profileOptions(true), Option{
			Name: "key", Repeatable: true, Pattern: values.KeyPattern, Completion: completeSharedKey, Description: "Stop sharing only this key; repeat for each key. Omission removes the link of the environment, or every link of the profile when their record cannot be read.",
		}),
		Output: func() map[string]any {
			return object(map[string]any{
				"profile": stringSchema(), "env": stringSchema(), "provider": stringSchema(), "remote": remoteSchema(), "unlinked": boolSchema(), "changed": boolSchema(),
				"items": arraySchema(object(map[string]any{"key": stringSchema(), "kind": kind()}, "key", "kind")), "next_actions": arraySchema(remedySchema()),
			}, "profile", "env", "provider", "unlinked", "changed", "items", "next_actions")
		},
		Run: a.unlinkValues,
	})
}

func (a *App) syncStatus(ctx context.Context, _ IO, request Request) (any, *protocol.Error) {
	store, failure := a.store(request.Options)
	if failure != nil {
		return nil, failure
	}
	outline, failure := store.OutlineSync(ctx, request.Options["env"])
	if failure != nil {
		return nil, failure
	}
	selected := ""
	if len(request.Args) > 0 {
		selected = request.Args[0]
	}
	env, one := request.Options["env"]
	links := []valuesync.Summary{}
	for _, link := range outline.Links {
		if (selected == "" || link.Provider == selected) && (!one || link.Env == env) {
			links = append(links, link)
		}
	}
	items, locked, failure := valuetransfer.Status(ctx, store, links, outline.Kinds)
	if failure != nil {
		return nil, failure
	}

	actions := []protocol.Remedy{}
	add := func(provider, env, message, effect, command string, extra ...string) {
		found := a.provider(provider)
		if found == nil {
			return
		}
		options := map[string]string{"profile": request.Options["profile"], "env": env}
		v := valueSync{request: Request{Options: options}, store: store, provider: found}
		actions = append(actions, v.local(message, effect, v.argv(command, false, extra...)))
	}
	switch {
	case locked != nil:
		remedies, _ := locked.Details["remedies"].([]protocol.Remedy)
		for _, remedy := range remedies[:min(len(remedies), 1)] {
			remedy.Message = "Unlock the vault to check for changes."
			actions = append(actions, remedy)
		}
	case len(items) == 0:
		if selected == "" && len(a.valueProviders) == 1 {
			selected = a.valueProviders[0].Name()
		}
		if provider := a.provider(selected); provider != nil {
			add(selected, env, "Link "+provider.Title()+" by pulling from it.", "value_write", "pull")
		}
	}
	for _, item := range items {
		for _, key := range item.Keys {
			if key.State == valuesync.VaultChanged || key.State == valuesync.VaultDeleted {
				add(item.Provider, item.Env, "Preview pushing the vault changes.", "read", "push", "--dry-run")
				break
			}
		}
	}
	return map[string]any{"profile": store.Profile, "complete": locked == nil, "items": items, "next_actions": actions}, nil
}

func (a *App) unlinkValues(ctx context.Context, _ IO, request Request) (any, *protocol.Error) {
	v, failure := a.valueSync(ctx, "unlink", request)
	if failure != nil {
		return nil, failure
	}
	env := request.Options["env"]
	result, err := valuetransfer.Unlink(ctx, v.store, v.provider.Name(), env, request.ListOptions["key"])
	if err != nil {
		return nil, v.failure(err)
	}
	items := []map[string]any{}
	for _, item := range result.Items {
		items = append(items, map[string]any{"key": item.Key, "kind": item.Kind})
	}
	changed, actions := result.Remote != nil || result.Discarded, []protocol.Remedy{}
	if result.Discarded {
		actions = append(actions, v.local("Link "+v.provider.Title()+" again by pulling from it.", "value_write", v.argv("pull", false)))
	}
	out := map[string]any{
		"profile": v.store.Profile, "env": env, "provider": v.provider.Name(), "unlinked": result.Whole && changed,
		"changed": changed, "items": items, "next_actions": actions,
	}
	if result.Remote != nil {
		out["remote"] = result.Remote
	}
	return out, nil
}
