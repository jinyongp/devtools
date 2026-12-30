package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/netops"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/prompt"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/proxy"
)

func hostsChangesText(changes []hosts.FileMappingChange) string {
	var text strings.Builder
	for _, change := range changes {
		verb := "Add"
		if change.Action == "remove" {
			verb = "Remove"
		}
		fmt.Fprintf(&text, "  %s %s -> %s\n", verb, change.Host, change.Address)
	}
	return text.String()
}

func hostsFileChangesText(changes []hosts.FileMappingChange) string {
	if len(changes) == 0 {
		return "  Normalize the Devtools-managed section of the hosts file.\n"
	}
	return hostsChangesText(changes)
}

func canReviewHosts(streams IO, request Request) bool {
	return prompt.Allowed(questionConditions(streams, request))
}

func (a *App) hostsRecoveryConfirmation(streams IO, request Request, continueWith string) func(context.Context, hosts.RecoveryStatus) *protocol.Error {
	if !canReviewHosts(streams, request) {
		return nil
	}
	return func(ctx context.Context, status hosts.RecoveryStatus) *protocol.Error {
		confirmed, e := askConfirmation(ctx, streams, a.hostsRecoveryQuestion(status, continueWith))
		if e != nil {
			return e
		}
		if !confirmed {
			return protocol.NewError("canceled", "Hosts recovery declined. Run the command again to review the pending change.", 130, nil)
		}
		return nil
	}
}

func (a *App) hostsRecoveryQuestion(status hosts.RecoveryStatus, continueWith string) string {
	question := "A hosts change is pending.\n"
	if ref := status.RouteRef; ref != nil && ref.Scope == "project" {
		profile := a.profileNamesForDisplay().Resolve(ref.Profile).Name
		question = fmt.Sprintf("A hosts change for %s/%s is pending.\n", profile, ref.Proxy)
	}
	if status.FileChanges != nil {
		question += hostsFileChangesText(*status.FileChanges)
	} else {
		changes := make([]hosts.FileMappingChange, 0, len(status.Changes))
		for _, change := range status.Changes {
			changes = append(changes, change.FileMappingChange)
		}
		question += hostsChangesText(changes)
	}
	if status.RecoveryAction == "finalize" {
		return question + "The hosts file already reflects this change. Record recovery" + continueWith + "?"
	}
	return question + "Administrator approval may be required. Apply this change" + continueWith + "?"
}

func hostsStatusGuidance(e *protocol.Error, invocation protocol.InvocationContext) *protocol.Error {
	if e.Details == nil {
		e.Details = map[string]any{}
	}
	e.Details["remedies"] = []protocol.Remedy{hosts.StatusAction().Remedy(invocation)}
	return e
}

func (a *App) recoverHosts(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
	hm, e := a.hostsManager(ctx, streams)
	if e != nil {
		return nil, e
	}
	finalizeOnly := r.Options["finalize-only"] == "true"
	if token := r.Options["apply"]; token != "" {
		if finalizeOnly {
			return hm.FinalizeRecovery(ctx, r.Options["request-id"], token)
		}
		return hm.Recover(ctx, r.Options["request-id"], token)
	}
	hm.ConfirmRecovery = a.hostsRecoveryConfirmation(streams, r, "")
	if hm.ConfirmRecovery == nil {
		message := "Use a foreground terminal to confirm recovery, or use --apply from hosts status."
		if r.Agent || prompt.InCI() || r.OutputFormat == presentation.FormatJSON {
			message = "Automated recovery requires --apply from hosts status."
		}
		return nil, hostsStatusGuidance(protocol.NewError("invalid_argument", message, 2, nil), r.Invocation)
	}
	status := hm.RecoveryStatus()
	if status.State == "none" {
		return map[string]any{"item": map[string]any{"state": "none", "os_write": "not_performed"}, "changed": false, "replayed": false}, nil
	}
	if status.Digest == "" {
		return nil, hostsStatusGuidance(protocol.NewError("recovery_required", "The pending hosts operation needs inspection before it can be recovered.", 3, nil), r.Invocation)
	}
	if finalizeOnly && status.RecoveryAction != "finalize" {
		return nil, hostsStatusGuidance(protocol.NewError("stale_preview", "The pending change now requires a hosts write. Review the current change.", 3, nil), r.Invocation)
	}
	return hm.RecoverReviewed(ctx, status)
}

func (a *App) registerHosts() {
	recoverToken := hostsConfirmationOption()
	recoverToken.Required = false
	recoverOutput := func() map[string]any {
		resolved := mutationSchema(map[string]any{
			"item": object(map[string]any{
				"state": enumStrings("resolved"), "method": enumStrings("apply_saved", "finalize", "rebase"), "os_write": hostsWriteSchema(),
				"origin_request_id": stringSchema(), "step_id": stringSchema(),
			}, "state", "method", "os_write"), "request_id": stringSchema(),
		}, "item", "request_id")
		noPending := mutationSchema(map[string]any{
			"item": object(map[string]any{"state": enumStrings("none"), "os_write": enumStrings("not_performed")}, "state", "os_write"),
		}, "item")
		return map[string]any{"oneOf": []any{resolved, noPending}}
	}
	a.commands = append(a.commands,
		Command{Name: "proxy hosts status", Description: "Inspect the pending hosts operation and the owner of each recorded mapping in the selected data store.", Output: func() map[string]any {
			return object(map[string]any{
				"item": hostsRecoveryStatusSchema(), "next_actions": arraySchema(remedySchema()),
				"owners": arraySchema(object(map[string]any{
					"owner": stringSchema(), "hosts": arraySchema(stringSchema()), "classification": stringSchema(),
				}, "owner", "hosts", "classification")),
				"orphaned_records": recordCountSchema(),
			}, "item", "next_actions")
		}, Run: func(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
			hm, e := a.hostsManager(ctx, streams)
			if e != nil {
				return nil, e
			}
			item := hm.RecoveryStatus()
			actions := []protocol.Remedy{}
			if item.Digest != "" {
				argv := []string{"devtools", "proxy", "hosts", "recover"}
				if !canReviewHosts(streams, r) {
					id := item.RecoveryRequestID
					if id == "" {
						id = protocol.NewRequestID()
					}
					argv = append(argv, "--apply", item.Digest, "--request-id", id)
				}
				effect, message := "system_write", "Apply the listed hosts changes and finish recovery."
				if item.RecoveryAction == "finalize" {
					effect, message = "value_write", "Finish recovery using the verified hosts file."
					argv = append(argv, "--finalize-only")
				}
				actions = append(actions, protocol.LocalAction(argv, nil, message, effect).Remedy(r.Invocation))
			}
			out := map[string]any{"item": item}
			// Recovery guidance stays available when ownership cannot be read.
			if records, ok := a.storedRecords(ctx, streams); ok {
				out["owners"] = records.Owners
				if count := records.Orphans(); count.Total() > 0 {
					out["orphaned_records"] = count
					actions = append(actions, count.Action("removed routes", r.Invocation))
				}
			}
			out["next_actions"] = actions
			return out, nil
		}},
		Command{Name: "proxy hosts recover", Description: "Review and resolve a pending hosts change in a terminal, or use the token from hosts status.", Options: []Option{
			recoverToken, requestIDOption(uuidPattern, supplied("apply")),
			{Name: "finalize-only", Boolean: true, Description: "Record recovery after verifying that the change is already reflected in the OS hosts file."},
		}, Output: recoverOutput, Run: a.recoverHosts},
	)
	for _, action := range []string{"preview", "apply", "remove"} {
		c := Command{Name: "proxy hosts " + action, Description: "Inspect or repair only devtools-owned hosts mappings; normal route starts prepare these automatically.", Arguments: []Argument{{Name: "name", Required: true, Pattern: project.ProfilePattern}}, Options: []Option{{Name: "global", Boolean: true, Description: "Select a global route."}, {Name: "dir", MinLength: 1, Description: "Project directory."}}, Output: func() map[string]any {
			if action != "preview" {
				return mutationSchema(map[string]any{"route_ref": routeRefSchema(), "os_write": hostsWriteSchema()}, "route_ref")
			}
			return object(map[string]any{
				"digest": stringSchema(), "changed": boolSchema(), "file_changes": hostsFileChangesSchema(),
				"mappings":     arraySchema(object(map[string]any{"host": stringSchema(), "address": stringSchema()}, "host", "address")),
				"next_actions": arraySchema(remedySchema()),
			}, "digest", "changed", "mappings")
		}}
		if action != "preview" {
			c.Options = append(c.Options, requestIDOption(uuidPattern))
		}
		c.Arguments[0].Completion = completeRoute
		if action == "apply" {
			c.Options = append(c.Options, hostsConfirmationOption())
		}
		c.Run = func(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
			m, e := a.proxyStore()
			if e != nil {
				return nil, e
			}
			st, e := managerPortStore(m).Read()
			if e != nil {
				return nil, e
			}
			hm, e := a.hostsManager(ctx, streams)
			if e != nil {
				return nil, e
			}
			name := r.Args[0]
			// Removal selects recorded mappings, so it needs neither the route's
			// listener nor its environment-backed values.
			removing := action == "remove"
			var ref network.RouteRef
			var definition project.Proxy
			directory := ""
			if r.Options["global"] == "true" {
				route := st.GlobalRoute(name)
				if route == nil {
					if removing {
						return nil, undeclaredHostsRoute(st, hm, network.RouteRef{}, r.Invocation)
					}
					return nil, portFailure("route_not_found")
				}
				ref = route.Ref()
				definition = project.Proxy{Host: route.Host, Listener: route.Listener, DNS: route.DNS}
			} else {
				dir := r.Options["dir"]
				if dir == "" {
					dir = "."
				}
				p, e := a.resolveStoredProject(dir, "")
				if e != nil {
					return nil, e
				}
				directory = p.Root
				instance := st.Find(p.Profile, "", p.Root)
				if instance == nil {
					return nil, portFailure("instance_not_found")
				}
				alias := ""
				if instance.Alias != nil {
					alias = *instance.Alias
				}
				ref = network.RouteRef{Scope: "project", Profile: p.Profile, InstanceID: instance.ID, Proxy: name}
				if !removing {
					resolved, e := p.ResolveNetwork(os.Environ(), alias, name)
					if e != nil {
						return nil, e
					}
					definition = resolved.Context.Proxies[name]
				} else if _, declared := p.Proxies[name]; !declared {
					return nil, undeclaredHostsRoute(st, hm, ref, r.Invocation)
				} else if resolved, e := p.ResolveNetwork(os.Environ(), alias, name); e == nil {
					// Only an earlier request's replay reads this; removal
					// itself needs no resolvable declaration.
					definition = resolved.Context.Proxies[name]
				}
			}
			owner, listenerID := ref.Key(), ""
			var desired []hosts.Mapping
			if !removing {
				listener := st.Listener(definition.Listener)
				if listener == nil {
					return nil, ports.MissingListener(definition.Listener)
				}
				dns := definition.DNS
				if dns == "" {
					dns = "auto"
				}
				if desired, e = proxy.DNSMapping(definition.Host, dns, *listener); e != nil {
					return nil, e
				}
				owner, listenerID = owner+"/"+listener.ID, listener.ID
			}
			if action == "preview" {
				result, e := hm.PreviewChange(owner, desired)
				if e != nil {
					return nil, e
				}
				argv := []string{"devtools", "proxy", "hosts", "apply", name, "--apply", result["digest"].(string), "--request-id", protocol.NewRequestID()}
				if r.Options["global"] == "true" {
					argv = append(argv, "--global")
				} else {
					argv = append(argv, "--dir", directory)
				}
				actions := []protocol.Remedy{}
				if effect, _ := result["effect"].(string); effect != "" {
					actions = append(actions, protocol.LocalAction(argv, nil, "Apply the reviewed hosts mappings.", effect).Remedy(r.Invocation))
				}
				delete(result, "effect")
				result["next_actions"] = actions
				return result, nil
			}
			type change struct {
				Action, Owner, Digest string
				Mappings              any
			}
			store := netops.Store{Data: m.Data}
			input := change{action, owner, r.Options["apply"], desired}
			// v0.54.1 journaled a removal with the declared listener and its
			// mappings. The same request must still resume or replay.
			if listener := st.Listener(definition.Listener); removing && listener != nil {
				dns := definition.DNS
				if dns == "" {
					dns = "auto"
				}
				if mappings, e := proxy.DNSMapping(definition.Host, dns, *listener); e == nil {
					earlier := change{action, ref.Key() + "/" + listener.ID, r.Options["apply"], mappings}
					if store.Recorded(r.Options["request-id"], earlier) {
						input, listenerID = earlier, listener.ID
					}
				}
			}
			return store.Apply(ctx, r.Options["request-id"], input, []string{"hosts-repair"}, func(*netops.Journal) (any, *protocol.Error) {
				hm := hm.ForRequest(r.Options["request-id"], "hosts-"+action, ref, listenerID)
				var result map[string]any
				if action == "remove" {
					result, e = hm.RemovePrefixResult(ctx, ref.Key()+"/")
				} else {
					result, e = hm.Change(ctx, owner, desired, r.Options["apply"])
				}
				if e != nil {
					if action == "apply" && e.Code == "stale_preview" {
						argv := []string{"devtools", "proxy", "hosts", "preview", name}
						if directory != "" {
							argv = append(argv, "--dir", directory)
						} else {
							argv = append(argv, "--global")
						}
						e.Details = map[string]any{
							"reason": "hosts_confirmation_changed", "retry": "after_refresh",
							"remedies": []protocol.Remedy{protocol.LocalAction(argv, nil, "Review the current mappings and apply with a new request UUID.", "read").Remedy(r.Invocation)},
						}
					}
					return nil, e
				}
				return map[string]any{"route_ref": ref, "changed": result["changed"], "os_write": result["os_write"]}, nil
			})
		}
		a.commands = append(a.commands, c)
	}
}

// undeclaredHostsRoute points at proxy prune, which removes what a removed
// declaration left behind. The preview is narrowed to ref when it has records;
// a removed global route or another checkout is found by the full preview.
func undeclaredHostsRoute(st *ports.State, hm hosts.Manager, ref network.RouteRef, invocation protocol.InvocationContext) *protocol.Error {
	argv := []string{"devtools", "proxy", "prune"}
	if ref.Valid() {
		owners, e := hm.Owners()
		if e != nil {
			return e
		}
		recorded := st.Activation(ref) != nil
		for _, owner := range owners {
			recorded = recorded || strings.HasPrefix(owner.Key, ref.Key()+"/")
		}
		if recorded {
			argv = append(argv, "--route-ref", ref.Key())
		}
	}
	failure := portFailure("route_not_found")
	failure.Message = "The selected route is not declared. Preview the records that removed routes left behind."
	failure.Details = map[string]any{"remedies": []protocol.Remedy{protocol.LocalAction(argv, nil, "Preview orphaned proxy records.", "read").Remedy(invocation)}}
	return failure
}

func hostsConfirmationOption() Option {
	return Option{Name: "apply", Required: true, Pattern: "^[0-9a-f]{64}$", Description: "Use the confirmation digest printed by the corresponding hosts read command."}
}

func enumStrings(values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values}
}

func hostsWriteSchema() map[string]any {
	return enumStrings("performed", "not_performed", "unknown")
}

func hostsRecoveryFields() map[string]any {
	return map[string]any{
		"state": enumStrings("none", "before", "after", "diverged", "unavailable"), "pending": map[string]any{"type": []string{"boolean", "null"}},
		"recovery_action": enumStrings("none", "apply_saved", "finalize", "rebase", "blocked"),
		"reason":          enumStrings("references_unavailable", "hosts_unavailable", "ownership_unknown", "mapping_conflict", "divergence_ambiguous", "isolated_write", "helper_input_too_large"),
	}
}

func hostsRecoveryStatusSchema() map[string]any {
	f := hostsRecoveryFields()
	f["changes"] = arraySchema(object(map[string]any{
		"action": enumStrings("add", "remove"), "owner": stringSchema(), "host": stringSchema(), "address": stringSchema(),
	}, "action", "owner", "host", "address"))
	f["file_changes"] = hostsFileChangesSchema()
	for _, key := range []string{"origin_request_id", "step_id", "listener_id", "recovery_request_id", "digest"} {
		f[key] = stringSchema()
	}
	f["route_ref"] = routeRefSchema()
	return object(f, "state", "pending", "changes", "recovery_action")
}

func hostsFileChangesSchema() map[string]any {
	return arraySchema(object(map[string]any{
		"action": enumStrings("add", "remove"), "host": stringSchema(), "address": stringSchema(),
	}, "action", "host", "address"))
}

func routeHostsAction(issue, name, directory, scope string, invocation protocol.InvocationContext) (protocol.Remedy, bool) {
	switch issue {
	case "hosts_recovery_required":
		return hosts.StatusAction().Remedy(invocation), true
	case "hosts_mapping_missing":
		if name == "" || scope != "global" && (scope != "project" || directory == "") {
			break
		}
		argv := []string{"devtools", "proxy", "hosts", "preview", name}
		if scope == "global" {
			argv = append(argv, "--global")
		} else {
			argv = append(argv, "--dir", directory)
		}
		return protocol.LocalAction(argv, nil, "Review the missing mapping for this route.", "read").Remedy(invocation), true
	}
	return protocol.Remedy{}, false
}
