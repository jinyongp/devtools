package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"

	"github.com/jinyongp/devtools/internal/idref"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/services"
)

const instanceSelectorPattern = `^([A-Za-z0-9][A-Za-z0-9._-]{0,127}|id:` + idref.HexDigits + `)$`

func portFailure(code string) *protocol.Error {
	return ports.ConditionError(code)
}
func (a *App) portStore() (ports.Store, *protocol.Error) {
	d, e := a.dataDirectory()
	return ports.Store{Directory: filepath.Join(filepath.Dir(d), "ports"), Probe: a.portProbe}, e
}
func (a *App) portDefaults() ([]int, *protocol.Error) {
	d, e := a.currentPaths()
	if e != nil {
		return nil, portFailure("invalid_config")
	}
	return ports.DefaultRange(filepath.Join(d.Config, "config.toml"))
}
func portOptions() []Option {
	return append(profileOptions(false), Option{Name: "instance", Pattern: instanceSelectorPattern, Completion: completeInstance, Description: "Instance alias or id:ID."}, Option{Name: "dir", MinLength: 1, Description: "Select a project directory."})
}
func instanceFields() map[string]any {
	return map[string]any{"profile": stringSchema(), "instance_id": stringSchema(), "alias": map[string]any{"type": []string{"string", "null"}}, "directory": stringSchema(), "location_status": map[string]any{"enum": []string{"available", "missing", "unknown"}}}
}
func assignmentFields() map[string]any {
	f := instanceFields()
	f["name"] = stringSchema()
	f["port"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 65535}
	f["protocol"] = map[string]any{"const": "tcp"}
	return f
}
func fieldsSchema(f map[string]any) map[string]any {
	keys := []string{}
	for k := range f {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return object(f, keys...)
}
func (a *App) registerPorts() {
	portDescriptions := map[string]string{
		"list":     "List persistent port assignments.",
		"show":     "Show one persistent port assignment.",
		"allocate": "Allocate or reuse a configured port assignment.",
		"check":    "Check occupancy and reachability for a port assignment.",
		"release":  "Release one unused port assignment.",
		"prune":    "Remove eligible records for unavailable execution locations.",
	}
	for _, action := range []string{"list", "show", "allocate", "check", "release", "prune"} {
		cmd := Command{Name: "port " + action, Description: portDescriptions[action], Options: portOptions()}
		if action != "list" && action != "prune" {
			cmd.Arguments = []Argument{{Name: "port-name", Required: true, Pattern: project.ProfilePattern, Completion: completePort}}
			if action == "allocate" {
				cmd.Arguments[0].Completion = completePortDeclaration
			}
		}
		f := assignmentFields()
		switch action {
		case "list":
			cmd.Output = object(map[string]any{"items": map[string]any{"type": "array", "items": fieldsSchema(f)}}, "items")
		case "allocate":
			cmd.Output = changedItemOutput(fieldsSchema(f))
		case "check":
			f["occupancy"] = map[string]any{"enum": []string{"free", "in_use", "unknown"}}
			f["tcp_reachable"] = map[string]any{"type": []string{"boolean", "null"}}
			cmd.Output = itemOutput(fieldsSchema(f))
		case "release":
			cmd.Output = object(map[string]any{"changed": map[string]any{"type": "boolean"}}, "changed")
		case "prune":
			ret := instanceFields()
			ret["reason"] = stringSchema()
			cmd.Output = object(remainingRecordFields(map[string]any{"changed": map[string]any{"type": "boolean"}, "removed": map[string]any{"type": "array", "items": fieldsSchema(instanceFields())}, "retained": map[string]any{"type": "array", "items": fieldsSchema(ret)}}), "changed", "removed", "retained")
		default:
			cmd.Output = itemOutput(fieldsSchema(f))
		}
		cmd.Run = func(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
			result, e := a.portCommand(ctx, action, r)
			if e != nil || action != "prune" {
				return result, e
			}
			if out, ok := result.(map[string]any); ok {
				removed := []string{}
				rows, _ := out["removed"].([]map[string]any)
				for _, row := range rows {
					id, _ := row["instance_id"].(string)
					removed = append(removed, id)
				}
				a.addRemainingRecords(ctx, streams, r, out, removed)
			}
			return result, nil
		}
		a.commands = append(a.commands, cmd)
	}
	instanceDescriptions := map[string]string{
		"list":   "List project execution locations.",
		"show":   "Show the selected project execution location.",
		"name":   "Assign an alias to the selected project execution location.",
		"move":   "Update the directory for a selected project execution location.",
		"remove": "Remove a selected project execution location when it is unused.",
	}
	for _, action := range []string{"list", "show", "name", "move", "remove"} {
		cmd := Command{Name: "instance " + action, Description: instanceDescriptions[action], Options: portOptions()}
		if action == "name" {
			cmd.Arguments = []Argument{{Name: "alias", Required: true, Pattern: project.ProfilePattern}}
		}
		if action == "move" || action == "remove" {
			cmd.Arguments = []Argument{{Name: "instance-selector", Required: true, Pattern: instanceSelectorPattern, Completion: completeInstance}}
		}
		if action == "name" || action == "move" || action == "remove" {
			options := []Option{}
			for _, option := range cmd.Options {
				if option.Name == "instance" || action == "remove" && option.Name == "dir" {
					continue
				}
				if action == "move" && option.Name == "dir" {
					option.Required = true
					option.Description = "New project directory."
				}
				options = append(options, option)
			}
			cmd.Options = options
		}
		f := instanceFields()
		switch action {
		case "list":
			cmd.Output = object(map[string]any{"items": map[string]any{"type": "array", "items": fieldsSchema(f)}}, "items")
		case "name", "move":
			cmd.Output = changedItemOutput(fieldsSchema(f))
		case "remove":
			cmd.Output = object(remainingRecordFields(map[string]any{"changed": map[string]any{"type": "boolean"}}), "changed")
		default:
			cmd.Output = itemOutput(fieldsSchema(f))
		}
		cmd.Run = func(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
			removed := []string{}
			result, e := a.instanceCommand(ctx, action, r, &removed)
			if out, ok := result.(map[string]any); ok && e == nil {
				a.addRemainingRecords(ctx, streams, r, out, removed)
			}
			return result, e
		}
		a.commands = append(a.commands, cmd)
	}
}

// Resolve the current location only when an explicit instance does not select it.
func (a *App) portTarget(r Request) (profile, selector, dir string, e *protocol.Error) {
	profile, selector, dir = r.Options["profile"], r.Options["instance"], r.Options["dir"]
	if selector != "" && dir != "" {
		return "", "", "", argumentError("Choose instance or dir.", "instance")
	}
	if selector != "" && profile != "" {
		return profile, selector, "", nil
	}
	if dir == "" {
		dir = "."
	}
	p, e := a.resolveStoredProject(dir, "")
	if e != nil {
		return "", "", "", e
	}
	if profile != "" && profile != p.Profile && selector == "" {
		return "", "", "", argumentError("Select an instance for another profile.", "instance")
	}
	if profile == "" {
		profile = p.Profile
	}
	return profile, selector, p.Root, nil
}
func assignmentResult(a ports.Assignment) map[string]any {
	row := instanceResult(a.Instance)
	row["name"], row["port"] = a.Name, a.Port
	row["protocol"] = "tcp"
	return row
}
func instanceResult(i ports.Instance) map[string]any {
	status := "available"
	info, e := os.Stat(i.Directory)
	if errors.Is(e, os.ErrNotExist) || e == nil && !info.IsDir() {
		status = "missing"
	} else if e != nil {
		status = "unknown"
	}
	return map[string]any{"profile": i.Profile, "instance_id": i.ID, "alias": i.Alias, "directory": i.Directory, "location_status": status}
}
func checkRelease(ctx context.Context, s ports.Store, st *ports.State, id string) *protocol.Error {
	if e := (services.Store{Data: filepath.Dir(s.Directory)}).Active(ctx, id); e != nil {
		return e
	}
	for _, a := range st.Assignments {
		if a.ID != id {
			continue
		}
		if e := s.Active(ctx, id, a.Name); e != nil {
			return e
		}
		free, e := s.Available(a.Port)
		if e != nil {
			return e
		}
		if !free {
			return portFailure("port_in_use")
		}
	}
	return nil
}
func (a *App) portCommand(ctx context.Context, action string, r Request) (any, *protocol.Error) {
	if action == "list" && r.Scope != nil {
		return a.listPortScope(r, false)
	}
	if action == "prune" {
		manager, e := a.serviceStore()
		if e != nil {
			return nil, e
		}
		unlock, err := manager.Lock(ctx)
		if err != nil {
			return nil, portFailure("io_error")
		}
		defer unlock()
	}
	profile, selector, dir, e := a.portTarget(r)
	if (action == "list" || action == "prune") && r.Options["profile"] != "" && r.Options["instance"] == "" && r.Options["dir"] == "" {
		profile, selector, dir, e = r.Options["profile"], "", "", nil
	}
	if e != nil {
		return nil, e
	}
	s, e := a.portStore()
	if e != nil {
		return nil, e
	}
	var result any
	apply := func(st *ports.State) (bool, *protocol.Error) {
		selector, condition := st.ResolveInstanceSelector(ctx, profile, "", selector)
		if condition != nil {
			return false, condition
		}
		i := st.Find(profile, selector, dir)
		if action == "list" {
			items := []map[string]any{}
			if selector != "" && i == nil {
				return false, portFailure("instance_not_found")
			}
			for _, v := range st.Assignments {
				if v.Profile == profile && (selector == "" && r.Options["dir"] == "" || i != nil && v.ID == i.ID) {
					items = append(items, assignmentResult(v))
				}
			}
			result = map[string]any{"items": items}
			return false, nil
		}
		if action == "prune" {
			if selector != "" && i == nil {
				return false, portFailure("instance_not_found")
			}
			removed := []map[string]any{}
			retained := []map[string]any{}
			ids := map[string]bool{}
			for _, v := range st.Instances {
				if v.Profile != profile || selector != "" && (i == nil || v.ID != i.ID) || r.Options["dir"] != "" && (i == nil || v.ID != i.ID) {
					continue
				}
				_, err := os.Stat(v.Directory)
				if err == nil {
					continue
				}
				reason := ""
				if !errors.Is(err, os.ErrNotExist) {
					reason = "io_error"
				} else if e := checkRelease(ctx, s, st, v.ID); e != nil {
					if condition := protocol.ContextError(ctx.Err()); condition != nil {
						return false, condition
					}
					reason = e.Code
				}
				if reason != "" {
					row := instanceResult(v)
					row["reason"] = reason
					retained = append(retained, row)
					continue
				}
				ids[v.ID] = true
				removed = append(removed, instanceResult(v))
			}
			instances := []ports.Instance{}
			assignments := []ports.Assignment{}
			for _, v := range st.Instances {
				if !ids[v.ID] {
					instances = append(instances, v)
				}
			}
			for _, v := range st.Assignments {
				if !ids[v.ID] {
					assignments = append(assignments, v)
				}
			}
			st.Instances, st.Assignments = instances, assignments
			result = map[string]any{"changed": len(removed) > 0, "removed": removed, "retained": retained}
			return len(removed) > 0, nil
		}
		name := r.Args[0]
		if action == "allocate" {
			root := dir
			if i != nil {
				root = i.Directory
			}
			if root == "" {
				return false, portFailure("instance_not_found")
			}
			p, e := a.resolveStoredProject(root, "")
			if e != nil {
				return false, e
			}
			if p.Root != root || p.Profile != profile {
				return false, portFailure("instance_conflict")
			}
			p, e = p.ResolvePorts(os.Environ(), []string{name})
			if e != nil {
				return false, e
			}
			def, ok := p.Ports[name]
			if !ok {
				return false, portFailure("port_not_found")
			}
			if i == nil {
				i, e = st.Register(profile, root)
				if e != nil {
					return false, e
				}
			}
			defaults, e := a.portDefaults()
			if e != nil {
				return false, e
			}
			v, created, e := s.Allocate(ctx, st, *i, name, def, defaults)
			if e != nil {
				return false, e
			}
			result = map[string]any{"item": assignmentResult(v), "changed": created}
			return created, nil
		}
		if i == nil {
			if action == "release" {
				result = map[string]bool{"changed": false}
				return false, nil
			}
			return false, portFailure("instance_not_found")
		}
		v := st.Get(i.ID, name)
		if v == nil {
			if action == "release" {
				result = map[string]bool{"changed": false}
				return false, nil
			}
			return false, portFailure("port_not_found")
		}
		switch action {
		case "show":
			result = map[string]any{"item": assignmentResult(*v)}
		case "check":
			row := assignmentResult(*v)
			free, e := s.Available(v.Port)
			row["occupancy"] = "free"
			row["tcp_reachable"] = nil
			if e != nil {
				row["occupancy"] = "unknown"
			} else {
				if !free {
					row["occupancy"] = "in_use"
				}
				row["tcp_reachable"] = ports.Reachable(ctx, v.Port)
			}
			result = map[string]any{"item": row}
		case "release":
			if e := s.Active(ctx, i.ID, name); e != nil {
				return false, e
			}
			free, e := s.Available(v.Port)
			if e != nil {
				return false, e
			}
			if !free {
				return false, portFailure("port_in_use")
			}
			items := []ports.Assignment{}
			for _, x := range st.Assignments {
				if x.ID != i.ID || x.Name != name {
					items = append(items, x)
				}
			}
			st.Assignments = items
			result = map[string]bool{"changed": true}
			return true, nil
		}
		return false, nil
	}
	if action == "allocate" || action == "release" || action == "prune" {
		e = s.Update(ctx, apply)
	} else {
		var st *ports.State
		st, e = s.Read()
		if e == nil {
			_, e = apply(st)
		}
	}
	return result, e
}

// instanceCommand reports the identity of a removed instance in removed.
func (a *App) instanceCommand(ctx context.Context, action string, r Request, removed *[]string) (any, *protocol.Error) {
	if action == "list" && r.Scope != nil {
		return a.listPortScope(r, true)
	}
	if action == "move" || action == "remove" {
		manager, e := a.serviceStore()
		if e != nil {
			return nil, e
		}
		unlock, err := manager.Lock(ctx)
		if err != nil {
			return nil, portFailure("io_error")
		}
		defer unlock()
	}
	if action == "name" && !project.ValidProfile(r.Args[0]) {
		return nil, argumentError("Invalid instance alias.", "alias")
	}
	destination := ""
	if action == "move" {
		destination = r.Options["dir"]
		if destination == "" {
			return nil, argumentError("Supply the new directory.", "dir")
		}
		delete(r.Options, "dir")
	}
	if action == "move" || action == "remove" {
		r.Options["instance"] = r.Args[0]
	}
	profile, selector, dir, e := a.portTarget(r)
	if action == "list" && r.Options["profile"] != "" && r.Options["instance"] == "" && r.Options["dir"] == "" {
		profile, selector, dir, e = r.Options["profile"], "", "", nil
	}
	if e != nil {
		return nil, e
	}
	s, e := a.portStore()
	if e != nil {
		return nil, e
	}
	var result any
	apply := func(st *ports.State) (bool, *protocol.Error) {
		selector, condition := st.ResolveInstanceSelector(ctx, profile, "", selector)
		if condition != nil {
			return false, condition
		}
		i := st.Find(profile, selector, dir)
		if action == "list" {
			items := []map[string]any{}
			if selector != "" && i == nil {
				return false, portFailure("instance_not_found")
			}
			for _, v := range st.Instances {
				if v.Profile == profile && (selector == "" && r.Options["dir"] == "" || i != nil && v.ID == i.ID) {
					items = append(items, instanceResult(v))
				}
			}
			result = map[string]any{"items": items}
			return false, nil
		}
		if action == "name" {
			alias := r.Args[0]
			existing := st.Find(profile, alias, "")
			if existing != nil && (i == nil || existing.ID != i.ID) {
				return false, portFailure("instance_conflict")
			}
			if i == nil {
				var e *protocol.Error
				i, e = st.Register(profile, dir)
				if e != nil {
					return false, e
				}
			}
			changed := i.Alias == nil || *i.Alias != alias
			i.Alias = &alias
			result = map[string]any{"item": instanceResult(*i), "changed": changed}
			return changed, nil
		}
		if i == nil {
			if action == "remove" {
				result = map[string]bool{"changed": false}
				return false, nil
			}
			return false, portFailure("instance_not_found")
		}
		switch action {
		case "show":
			result = map[string]any{"item": instanceResult(*i)}
		case "move":
			if e := (services.Store{Data: filepath.Dir(s.Directory)}).Active(ctx, i.ID); e != nil {
				return false, e
			}
			p, e := a.resolveStoredProject(destination, "")
			if e != nil {
				return false, e
			}
			if p.Profile != profile {
				return false, portFailure("instance_conflict")
			}
			existing := st.Find(profile, "", p.Root)
			if existing != nil && existing.ID != i.ID {
				return false, portFailure("instance_conflict")
			}
			for _, v := range st.Assignments {
				if v.ID == i.ID {
					if e := s.Active(ctx, i.ID, v.Name); e != nil {
						return false, e
					}
				}
			}
			changed := i.Directory != p.Root
			i.Directory = p.Root
			result = map[string]any{"item": instanceResult(*i), "changed": changed}
			return changed, nil
		case "remove":
			if e := (services.Store{Data: filepath.Dir(s.Directory)}).Active(ctx, i.ID); e != nil {
				return false, e
			}
			for _, v := range st.Assignments {
				if v.ID == i.ID {
					return false, portFailure("instance_conflict")
				}
			}
			items := []ports.Instance{}
			for _, v := range st.Instances {
				if v.ID != i.ID {
					items = append(items, v)
				}
			}
			st.Instances = items
			*removed = append(*removed, i.ID)
			result = map[string]any{"changed": true}
			return true, nil
		}
		return false, nil
	}
	if action == "list" || action == "show" {
		var st *ports.State
		st, e = s.Read()
		if e == nil {
			_, e = apply(st)
		}
	} else {
		e = s.Update(ctx, apply)
	}
	return result, e
}
