package cli

import (
	"context"
	"encoding/json"

	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/proxy"
)

func pruneItemSchema() map[string]any {
	return object(map[string]any{
		"kind": enumStrings(proxy.PruneOwner, proxy.PruneActivation, proxy.PruneRoute),
		"key":  stringSchema(), "route_ref": routeRefSchema(), "profile_name": stringSchema(), "directory": stringSchema(),
		"listener": stringSchema(), "hosts": arraySchema(stringSchema()), "status": stringSchema(),
		"exposure_ids": arraySchema(stringSchema()), "remedies": arraySchema(remedySchema()),
	}, "kind", "key", "profile_name", "directory", "listener", "hosts", "status", "exposure_ids")
}

func (a *App) registerNetworkPrune() {
	c := Command{Name: "proxy prune", Description: "Preview or remove hosts mappings and activation records left by routes that no longer exist. Declarations are not changed.", Options: []Option{
		{Name: "listener", Pattern: project.ProfilePattern, Description: "Limit to one listener; omission includes every listener."},
		{Name: "owner", Repeatable: true, Unique: true, MinLength: 1, Description: "Hosts owner key from a preview; naming records replaces the default selection."},
		{Name: "route-ref", Repeatable: true, Unique: true, MinLength: 1, Description: "Route key from a preview; selects its hosts owners and activation record."},
		{Name: "apply", Description: "Digest returned by the prune preview."},
		requestIDOption(uuidPattern, supplied("apply")),
	}, Output: func() map[string]any {
		strings := arraySchema(stringSchema())
		plan := object(map[string]any{
			"digest": stringSchema(), "selection": object(map[string]any{"listener": stringSchema(), "owners": strings, "route_refs": strings}, "listener", "owners", "route_refs"),
			"hosts_owners": arraySchema(pruneItemSchema()), "activations": arraySchema(pruneItemSchema()), "excluded": arraySchema(pruneItemSchema()),
		}, "digest", "selection", "hosts_owners", "activations", "excluded")
		return map[string]any{"oneOf": []any{object(map[string]any{"item": plan}, "item"), mutationSchema(map[string]any{"item": plan}, "item")}}
	}}
	c.Options[0].Completion = completeListener
	c.Run = func(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
		m, e := a.proxyStore()
		if e != nil {
			return nil, e
		}
		hm, e := a.hostsManager(ctx, streams)
		if e != nil {
			return nil, e
		}
		selection := proxy.PruneSelection{Listener: r.Options["listener"], Owners: r.ListOptions["owner"], RouteRefs: r.ListOptions["route-ref"]}
		if r.Options["apply"] == "" {
			plan, e := m.PrunePreview(ctx, selection, hm)
			if e != nil {
				return nil, e
			}
			return pruneGuidance(map[string]any{"item": plan}, r.Invocation)
		}
		result, e := m.Prune(ctx, selection, r.Options["apply"], r.Options["request-id"], hm)
		if e != nil {
			return nil, e
		}
		return pruneGuidance(result, r.Invocation)
	}
	a.commands = append(a.commands, c)
}

// emptyPrune reports a preview that offers nothing to apply.
func emptyPrune(out map[string]any) bool {
	item, _ := out["item"].(map[string]any)
	owners, _ := item["hosts_owners"].([]any)
	activations, _ := item["activations"].([]any)
	return len(owners)+len(activations) == 0
}

// pruneGuidance adds the next command to each record left in place. It is built
// per invocation, so a replayed result keeps the caller's data store.
func pruneGuidance(result any, invocation protocol.InvocationContext) (any, *protocol.Error) {
	out := publicResultObject(result)
	if out == nil {
		return nil, protocol.NewError("internal_error", "Cannot describe the prune result.", 1, nil)
	}
	item, _ := out["item"].(map[string]any)
	excluded, _ := item["excluded"].([]any)
	selection, _ := item["selection"].(map[string]any)
	owners, _ := selection["owners"].([]any)
	routes, _ := selection["route_refs"].([]any)
	named := len(owners)+len(routes) > 0
	for _, value := range excluded {
		row, _ := value.(map[string]any)
		var record proxy.PruneItem
		body, err := json.Marshal(row)
		if err != nil || json.Unmarshal(body, &record) != nil {
			return nil, protocol.NewError("internal_error", "Cannot describe the prune result.", 1, nil)
		}
		remedies := []protocol.Remedy{}
		add := func(argv []string, message, effect string) {
			remedies = append(remedies, protocol.LocalAction(argv, nil, message, effect).Remedy(invocation))
		}
		switch proxy.OwnershipStatus(record.Status) {
		case proxy.OwnershipPinned:
			for _, id := range record.ExposureIDs {
				add([]string{"devtools", "expose", "stop", id}, "Stop this exposure to release its pin, then preview again.", "value_write")
			}
		case proxy.OwnershipLocationMissing, proxy.OwnershipConfigUnavailable, proxy.OwnershipConfigInvalid, proxy.OwnershipUnrecognized:
			if !named {
				// A moved checkout keeps its records; offer that before removal.
				if record.Status == string(proxy.OwnershipLocationMissing) && record.RouteRef != nil {
					location := proxy.MissingLocation{InstanceID: record.RouteRef.InstanceID, ProfileName: record.ProfileName, Directory: record.Directory}
					remedies = append(remedies, location.MoveAction(invocation))
				}
				option := "--route-ref"
				if record.Kind == proxy.PruneOwner {
					option = "--owner"
				}
				add([]string{"devtools", "proxy", "prune", option, record.Key}, "Preview removing this unconfirmed record by name.", "read")
			}
		case proxy.OwnershipCurrent:
			if record.RouteRef != nil && record.RouteRef.Scope == "project" && record.Directory != "" {
				add([]string{"devtools", "proxy", "hosts", "remove", record.RouteRef.Proxy, "--dir", record.Directory}, "This route is still declared; remove its mapping only if intended.", "system_write")
			}
		}
		if len(remedies) > 0 {
			row["remedies"] = remedies
		}
	}
	return out, nil
}
