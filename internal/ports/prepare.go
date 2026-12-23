package ports

import (
	"context"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
)

type Prepared struct {
	Bind        map[string]string
	Args        []string
	Assignments []Assignment
}

// ServingPreparation controls when a launcher checks and claims its ports.
type ServingPreparation uint8

const (
	ClaimServing ServingPreparation = iota
	CheckServing
	DeferServing
)

func (s Store) Prepare(ctx context.Context, p project.Context, c project.Command, env string, valuesState *values.State, defaults []int, preview bool) (Prepared, func(), *protocol.Error) {
	return s.PrepareWithEnvironment(ctx, p, c, env, valuesState, defaults, preview, os.Environ())
}

func (s Store) PrepareWithEnvironment(ctx context.Context, p project.Context, c project.Command, env string, valuesState *values.State, defaults []int, preview bool, parent []string) (Prepared, func(), *protocol.Error) {
	return s.PrepareForLauncher(ctx, p, c, env, valuesState, defaults, preview, parent, ClaimServing, nil)
}

// PrepareForLauncher freezes assignments/bindings before an old server stops.
// Deferred serving claims are acquired against these exact assignments later.
func (s Store) PrepareForLauncher(ctx context.Context, p project.Context, c project.Command, env string, valuesState *values.State, defaults []int, preview bool, parent []string, serving ServingPreparation, validate func(Prepared) *protocol.Error) (Prepared, func(), *protocol.Error) {
	result := Prepared{}
	var resolveErr *protocol.Error
	p, resolveErr = p.ResolvePorts(parent, c.Serve)
	if resolveErr != nil {
		return result, func() {}, resolveErr
	}
	release := func() {}
	change := func(st *State) (bool, *protocol.Error) {
		before := len(st.Instances)
		i := st.Find(p.Profile, "", p.Root)
		if len(c.Serve) > 0 && i == nil {
			var e *protocol.Error
			i, e = st.Register(p.Profile, p.Root)
			if e != nil {
				return false, e
			}
		}
		changed := len(st.Instances) != before
		names := append([]string{}, c.Serve...)
		sort.Strings(names)
		for _, name := range names {
			def, ok := p.Ports[name]
			if !ok {
				return false, fail("port_not_found")
			}
			if serving != DeferServing {
				if e := s.Active(ctx, i.ID, name); e != nil {
					port := 0
					if assignment := st.Get(i.ID, name); assignment != nil {
						port = assignment.Port
					}
					return false, describeRunFailure(e, p.Profile, p.Root, i.ID, name, port)
				}
			}
			a, created, e := s.Allocate(ctx, st, *i, name, def, defaults)
			if e != nil {
				port := 0
				if def.Port != nil && def.Strict {
					port = *def.Port
				}
				return false, describeRunFailure(e, p.Profile, p.Root, i.ID, name, port)
			}
			if serving != DeferServing {
				free, e := s.Available(a.Port)
				if e != nil {
					return false, e
				}
				if !free {
					return false, describeRunFailure(fail("port_in_use"), p.Profile, p.Root, i.ID, name, a.Port)
				}
			}
			changed = changed || created
			result.Assignments = append(result.Assignments, a)
		}
		bind, e := st.Bind(p, c, env, valuesState)
		if e != nil {
			return false, e
		}
		result.Bind = bind
		result.Args, e = project.ExpandExec(c.Exec, bind)
		if e != nil {
			return false, e
		}
		if validate != nil {
			if e := validate(result); e != nil {
				return false, e
			}
		}
		if !preview && serving == ClaimServing && len(names) > 0 {
			var e *protocol.Error
			release, e = s.Claim(ctx, i.ID, names)
			if e != nil {
				for _, name := range names {
					if facts, ok := e.Details["facts"].(map[string]any); ok && facts["service"] != nil && facts["service"] != name {
						continue
					}
					if assignment := st.Get(i.ID, name); assignment != nil {
						e = describeRunFailure(e, p.Profile, p.Root, i.ID, name, assignment.Port)
						break
					}
				}
				return false, e
			}
		}
		return changed, nil
	}
	var e *protocol.Error
	if preview {
		var st *State
		st, e = s.Read()
		if e == nil {
			_, e = change(st)
		}
	} else {
		e = s.Update(ctx, change)
	}
	if e != nil {
		release()
		return Prepared{}, func() {}, s.finishRunFailure(ctx, e)
	}
	return result, release, nil
}
func (st *State) Bind(p project.Context, c project.Command, env string, state *values.State) (map[string]string, *protocol.Error) {
	out, pending, err := st.bind(p, c, env, state, false)
	if err != nil {
		return nil, err
	}
	if len(pending) != 0 {
		return nil, fail("binding_reference_error")
	}
	return out, nil
}

// BindValidation resolves bindings that are already represented in the current
// registry without checking/claiming served-port runtime ownership. A direct
// binding to a port served by this same command may remain pending when a
// config change introduces a new assignment that can only exist after restart.
func (st *State) BindValidation(p project.Context, c project.Command, env string, state *values.State) (map[string]string, map[string]bool, *protocol.Error) {
	return st.bind(p, c, env, state, true)
}

func (st *State) bind(p project.Context, c project.Command, env string, state *values.State, allowPendingServe bool) (map[string]string, map[string]bool, *protocol.Error) {
	out := map[string]string{}
	pending := map[string]bool{}
	sec := map[string]bool{}
	if state != nil {
		list, err := state.List(values.Secret, env)
		if err != nil {
			return nil, nil, err
		}
		for _, metadata := range list {
			sec[metadata.Key] = true
		}
	}
	served := map[string]bool{}
	for _, name := range c.Serve {
		served[name] = true
	}
	pendingSelfServe := func(profile, instance, port string) bool {
		if profile == "" {
			profile = p.Profile
		}
		return allowPendingServe && profile == p.Profile && instance == "" && served[port]
	}

	keys := []string{}
	for key := range c.Bind {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var registry profilekey.Registry
	if st.profileRoot != "" && len(keys) > 0 {
		var failure *protocol.Error
		registry, failure = profilekey.ReadRegistry(st.profileRoot)
		if failure != nil {
			return nil, nil, failure
		}
	}
	for _, key := range keys {
		binding := c.Bind[key]
		if sec[key] {
			return nil, nil, fail("binding_conflict")
		}
		if binding.Template != nil {
			continue
		}
		profile := registry.Resolve(binding.Profile).Storage
		if profile == "" {
			profile = p.Profile
		}
		if profile != p.Profile && binding.Instance == "" {
			return nil, nil, fail("binding_reference_error")
		}
		instance := st.Find(profile, binding.Instance, p.Root)
		service := binding.Port
		if binding.Proxy != "" && profile == p.Profile {
			if definition, ok := p.Proxies[binding.Proxy]; ok {
				service = definition.Port
			}
		}
		if instance == nil {
			if pendingSelfServe(profile, binding.Instance, service) {
				pending[key] = true
				continue
			}
			return nil, nil, fail("instance_not_found")
		}
		info, err := os.Stat(instance.Directory)
		if err != nil || !info.IsDir() {
			return nil, nil, fail("instance_not_found")
		}
		if binding.Proxy != "" {
			selected := p
			if instance.Profile != p.Profile || instance.Directory != p.Root {
				var e *protocol.Error
				selected, e = st.resolveProject(instance.Directory)
				if e != nil {
					return nil, nil, e
				}
				if selected.Root != instance.Directory || selected.Profile != instance.Profile {
					return nil, nil, fail("instance_conflict")
				}
			}
			endpoint, e := st.ProjectEndpoint(selected, *instance, binding.Proxy)
			if e != nil {
				if e.Code == "port_not_found" && pendingSelfServe(profile, binding.Instance, service) {
					pending[key] = true
					continue
				}
				return nil, nil, e
			}
			if endpoint.Status == "activation_required" {
				return nil, nil, fail("activation_required")
			}
			if st.EndpointConflict(endpoint) {
				return nil, nil, fail("host_conflict")
			}
			out[key] = endpoint.RouteURL
			continue
		}
		assignment := st.Get(instance.ID, binding.Port)
		if assignment == nil {
			if pendingSelfServe(profile, binding.Instance, binding.Port) {
				pending[key] = true
				continue
			}
			return nil, nil, fail("port_not_found")
		}
		out[key] = strconv.Itoa(assignment.Port)
		if binding.Format == "url" {
			out[key] = network.BackendURL(assignment.Port)
		}
	}
	if e := bindTemplates(c, keys, env, state, out, pending); e != nil {
		return nil, nil, e
	}
	return out, pending, nil
}

// BindURLs resolves the bindings of a Compose target, whose proxies are
// served by the Docker mode gateway at urls instead of by a host listener.
func BindURLs(c project.Command, urls map[string]string, env string, state *values.State) (map[string]string, *protocol.Error) {
	secrets, e := state.List(values.Secret, env)
	if e != nil {
		return nil, e
	}
	keys, out := []string{}, map[string]string{}
	for key, binding := range c.Bind {
		for _, secret := range secrets {
			if secret.Key == key {
				return nil, fail("binding_conflict")
			}
		}
		keys = append(keys, key)
		if binding.Template != nil {
			continue
		}
		url, ok := urls[binding.Proxy]
		if !ok {
			return nil, fail("route_not_found")
		}
		out[key] = url
	}
	sort.Strings(keys)
	if e := bindTemplates(c, keys, env, state, out, map[string]bool{}); e != nil {
		return nil, e
	}
	return out, nil
}

// bindTemplates expands template bindings from the direct ones in out.
func bindTemplates(c project.Command, keys []string, env string, state *values.State, out map[string]string, pending map[string]bool) *protocol.Error {
	for _, key := range keys {
		binding := c.Bind[key]
		if binding.Template == nil {
			continue
		}
		deferred := false
		value, err := project.Expand(*binding.Template, func(ref string) (string, bool) {
			if strings.HasPrefix(ref, "bind.") {
				name := strings.TrimPrefix(ref, "bind.")
				target, ok := c.Bind[name]
				if !ok || target.Template != nil {
					return "", false
				}
				if pending[name] {
					deferred = true
					return "", true
				}
				value, ok := out[name]
				return value, ok
			}
			if strings.HasPrefix(ref, "var.") && state != nil {
				value, _, err := state.GetVariable(strings.TrimPrefix(ref, "var."), env)
				return value, err == nil
			}
			return "", false
		})
		if err != nil {
			return err
		}
		if deferred {
			pending[key] = true
			continue
		}
		out[key] = value
	}
	return nil
}

// CheckPrepared checks every frozen assignment before a replacement stops its
// authenticated predecessor. Only that predecessor's matching claims may be
// busy. ClaimPrepared still requires the ports to be free after cleanup.
func (s Store) CheckPrepared(ctx context.Context, assignments []Assignment, predecessor RunOwner) *protocol.Error {
	return s.checkReplacement(ctx, assignments, predecessor, nil)
}

// CheckRecoveredPredecessor allows an occupied port only when the caller can
// match every observed listener to the group it has separately authenticated.
func (s Store) CheckRecoveredPredecessor(ctx context.Context, assignments []Assignment, owns func(int) bool) *protocol.Error {
	return s.checkReplacement(ctx, assignments, RunOwner{}, func(port int) bool {
		observation := ObserveListener(ctx, port)
		if observation.Status != "observed" || len(observation.Processes) == 0 {
			return false
		}
		for _, listener := range observation.Processes {
			if !owns(listener.PID) {
				return false
			}
		}
		return true
	})
}

func (s Store) checkReplacement(ctx context.Context, assignments []Assignment, predecessor RunOwner, acceptListener func(int) bool) *protocol.Error {
	state, err := s.Read()
	if err != nil {
		return err
	}
	for _, assignment := range assignments {
		if e := s.checkPrepared(ctx, state, assignment, predecessor, acceptListener); e != nil {
			return s.finishRunFailure(ctx, e)
		}
	}
	return nil
}

func (s Store) checkPrepared(ctx context.Context, state *State, assignment Assignment, predecessor RunOwner, acceptListener func(int) bool) *protocol.Error {
	if ctx.Err() != nil {
		return protocol.ContextError(ctx.Err())
	}
	current := state.Get(assignment.Instance.ID, assignment.Name)
	if current == nil || current.Port != assignment.Port || current.Instance.Profile != assignment.Instance.Profile || current.Instance.Directory != assignment.Instance.Directory {
		return fail("port_assignment_changed")
	}
	if e := s.Active(ctx, assignment.Instance.ID, assignment.Name); e != nil {
		facts, _ := e.Details["facts"].(map[string]any)
		owner, _ := facts["owner"].(map[string]any)
		if e.Code == "port_run_active" && predecessor.ExecutionID != "" && owner["status"] == "verified" && owner["execution_id"] == predecessor.ExecutionID && owner["command"] == predecessor.Command && owner["kind"] == predecessor.Kind {
			return nil
		}
		return describeRunFailure(e, assignment.Profile, assignment.Directory, assignment.Instance.ID, assignment.Name, assignment.Port)
	}
	free, err := s.Available(assignment.Port)
	if err != nil {
		return err
	}
	if !free && (acceptListener == nil || !acceptListener(assignment.Port)) {
		return describeRunFailure(fail("port_in_use"), assignment.Profile, assignment.Directory, assignment.Instance.ID, assignment.Name, assignment.Port)
	}
	return nil
}

// ClaimPrepared accepts only the already frozen assignments. It never resolves
// config or profile values after an old process was stopped.
func (s Store) ClaimPrepared(ctx context.Context, assignments []Assignment) (func(), *protocol.Error) {
	release := func() {}
	if len(assignments) == 0 {
		return release, nil
	}
	releases := []func(){}
	release = func() {
		for _, r := range releases {
			r()
		}
	}
	err := s.Update(ctx, func(st *State) (bool, *protocol.Error) {
		for _, a := range assignments {
			if err := s.checkPrepared(ctx, st, a, RunOwner{}, nil); err != nil {
				return false, err
			}
			claimed, err := s.Claim(ctx, a.Instance.ID, []string{a.Name})
			if err != nil {
				return false, describeRunFailure(err, a.Profile, a.Directory, a.Instance.ID, a.Name, a.Port)
			}
			releases = append(releases, claimed)
		}
		return false, nil
	})
	if err != nil {
		release()
		return func() {}, s.finishRunFailure(ctx, err)
	}
	return release, nil
}
