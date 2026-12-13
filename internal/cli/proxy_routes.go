package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/netops"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

func (a *App) hostsManager(ctx context.Context, streams IO) (hosts.Manager, *protocol.Error) {
	d, e := a.currentPaths()
	if e != nil {
		return hosts.Manager{}, portFailure("io_error")
	}
	profiles, failure := a.dataDirectory()
	if failure != nil {
		return hosts.Manager{}, failure
	}
	response, fromCLI := ctx.Value(responseContextKey{}).(responseContext)
	manager := hosts.Manager{Data: filepath.Dir(profiles), Isolated: d.IsolatedRoot != "", Terminal: !response.agent && interactive(streams)}
	if manager.Terminal && response.format != presentation.FormatJSON && streams.Err != nil {
		manager.ReportProgress = true
		manager.Preview = func(changes []hosts.FileMappingChange) {
			defer progress.Suspend(ctx)()
			fmt.Fprintln(streams.Err, "Pending changes to Devtools hosts mappings")
			fmt.Fprint(streams.Err, hostsFileChangesText(changes))
			fmt.Fprintln(streams.Err, "Administrator approval may be required.")
		}
	}
	if fromCLI {
		manager = manager.WithOrigin(response.requestID)
	}
	if a.configureHosts != nil {
		a.configureHosts(&manager)
	}
	return manager, nil
}
func (a *App) registerProxyRoutes() {
	a.registerHosts()
	a.registerGlobalRun()
	a.registerExpose()
	for _, action := range []string{"add", "rm", "clear", "up", "down"} {
		c := Command{Name: "proxy " + action, Description: "Manage global declarations or activate/deactivate selected routes without starting backend processes.", Options: []Option{{Name: "global", Boolean: true, Description: "Select projectless global routes."}, {Name: "all", Boolean: true, Description: "Explicitly select all routes in the selected scope."}, requestIDOption(uuidPattern)}, Output: map[string]any{"type": "object"}}
		if action != "clear" {
			c.Arguments = []Argument{{Name: "name", Required: action == "add" || action == "rm", Pattern: project.ProfilePattern}}
			if action != "add" {
				c.Arguments[0].Completion = completeRoute
			}
		}
		c.Output = routeMutationSchema(action)
		if action == "add" {
			c.Arguments = append(c.Arguments, Argument{Name: "port", Required: true, Pattern: positiveIntegerPattern})
			c.Options = append(c.Options, Option{Name: "host-policy", Pattern: "^(rewrite|preserve)$", Description: "Backend Host policy; omission preserves the existing rewrite behavior."})
			c.Options = append(c.Options, Option{Name: "host", Required: true, Description: "DNS hostname."}, Option{Name: "listener", Pattern: project.ProfilePattern, Completion: completeListener, Description: "Listener name; omission selects default."}, Option{Name: "dns", Pattern: "^(auto|hosts|external)$", Description: "DNS preparation policy; omission selects auto."})
		} else if action == "up" || action == "down" {
			c.Options = append(c.Options, Option{Name: "dir", MinLength: 1, Description: "Project directory; omission selects current directory."})
		}
		c.Run = func(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
			global, all := r.Options["global"] == "true", r.Options["all"] == "true"
			if (action == "add" || action == "rm" || action == "clear") && !global {
				return nil, argumentError("Project routes are declared in devtools.toml; this command requires --global.", "global")
			}
			if action == "clear" && !all || action != "clear" && all && len(r.Args) > 0 || action == "add" && all || action == "rm" && all {
				return nil, argumentError("Choose a name or explicit --all; clear requires --global --all.", "")
			}
			m, e := a.proxyStore()
			if e != nil {
				return nil, e
			}
			hm, e := a.hostsManager(ctx, streams)
			if e != nil {
				return nil, e
			}
			if action == "add" {
				port, e := strconv.Atoi(r.Args[1])
				if e != nil || port < 1 || port > 65535 {
					return nil, argumentError("Expected port 1..65535.", "port")
				}
				result, err := m.AddGlobalWithHostPolicy(ctx, r.Args[0], port, r.Options["host"], r.Options["listener"], r.Options["dns"], network.HostPolicy(r.Options["host-policy"]), r.Options["request-id"])
				return publicHostPolicy(result), err
			}
			if action == "rm" || action == "clear" {
				result, err := m.RemoveGlobals(ctx, r.Args, all, hm, r.Options["request-id"])
				return publicHostPolicy(result), err
			}
			if !all && len(r.Args) != 1 {
				return nil, argumentError("Choose a route name or --all.", "")
			}
			st, e := managerPortStore(m).Read()
			if e != nil {
				return nil, e
			}
			p := project.Context{}
			refs := []network.RouteRef{}
			if global {
				if all && st.Network != nil {
					for _, route := range st.Network.Routes {
						refs = append(refs, route.Ref())
					}
				} else if !all {
					route := st.GlobalRoute(r.Args[0])
					if route == nil {
						return nil, portFailure("route_not_found")
					}
					refs = append(refs, route.Ref())
				}
			} else {
				dir := r.Options["dir"]
				if dir == "" {
					dir = "."
				}
				p, e = a.resolveStoredProject(dir, "")
				if e != nil {
					return nil, e
				}
				instance := st.Find(p.Profile, "", p.Root)
				if instance == nil {
					return nil, portFailure("instance_not_found")
				}
				names := r.Args
				if all {
					names = []string{}
					for name := range p.Proxies {
						names = append(names, name)
					}
					sort.Strings(names)
				}
				for _, name := range names {
					if _, ok := p.Proxies[name]; !ok {
						return nil, portFailure("route_not_found")
					}
					refs = append(refs, network.RouteRef{Scope: "project", Profile: p.Profile, InstanceID: instance.ID, Proxy: name})
				}
			}
			if action == "up" {
				if e := ensureInstalledNetwork(ctx, m, hm, r.Options["request-id"]); e != nil {
					return nil, e
				}
			}
			if !all {
				if action == "up" {
					return routeUp(ctx, streams, m, refs[0], p, os.Environ(), hm, r.Options["request-id"])
				}
				return m.RouteDown(ctx, refs[0], hm, r.Options["request-id"])
			}
			return (netops.Store{Data: m.Data}).Apply(ctx, r.Options["request-id"], struct {
				Action string
				Global bool
				Root   string
			}{action, global, p.Root}, []string{"route-batch"}, func(j *netops.Journal) (any, *protocol.Error) {
				type child struct {
					Ref network.RouteRef
					ID  string
				}
				var selected []child
				present, e := j.Get("selected", &selected)
				if e != nil {
					return nil, e
				}
				if !present {
					for _, ref := range refs {
						selected = append(selected, child{ref, tasks.ID()})
					}
					if e := j.Set("selected", selected); e != nil {
						return nil, e
					}
				}
				items := []any{}
				outcomes := []map[string]any{}
				changed := false
				for index, child := range selected {
					var result any
					var e *protocol.Error
					if action == "up" {
						result, e = routeUp(ctx, streams, m, child.Ref, p, os.Environ(), hm, child.ID)
					} else {
						result, e = m.RouteDown(ctx, child.Ref, hm, child.ID)
					}
					if e != nil {
						if changed {
							for _, remaining := range selected[index+1:] {
								outcomes = append(outcomes, routeOutcomeRow(remaining.Ref, "not_attempted", false))
							}
							e = protocol.WithOutcomes(e, "partial", outcomes...)
						}
						return nil, e
					}
					if childResult, ok := result.(map[string]any); ok {
						childChanged := childResult["changed"] == true
						changed = changed || childChanged
						if action == "up" {
							if childResult["replayed"] == true {
								if e := m.VerifyRoutePrepared(ctx, child.Ref, hm); e != nil {
									outcomes = append(outcomes, routeOutcomeRow(child.Ref, "committed", childChanged))
									effects := "none"
									if changed {
										effects = "partial"
									}
									return nil, protocol.WithOutcomes(e, effects, outcomes...)
								}
								if item, ok := childResult["item"].(map[string]any); ok {
									item["prepared"] = true
								}
							}
							outcomes = append(outcomes, routeOutcomeRow(child.Ref, "prepared", childChanged))
						} else {
							outcomes = append(outcomes, routeOutcomeRow(child.Ref, "disabled", childChanged))
						}
					}
					items = append(items, result)
				}
				return map[string]any{"items": items, "changed": changed}, nil
			})
		}
		a.commands = append(a.commands, c)
	}
}

func routeOutcomeRow(ref network.RouteRef, state string, changed bool) map[string]any {
	name := ref.Proxy
	if name == "" {
		name = ref.RouteID
	}
	return map[string]any{"kind": "route", "name": name, "state": state, "changed": changed}
}
