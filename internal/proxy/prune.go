package proxy

import (
	"context"
	"slices"
	"sort"

	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/netops"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
)

// PruneSelection narrows a prune. Naming owners or routes replaces the default
// selection of confirmed orphans.
type PruneSelection struct {
	Listener  string   `json:"listener"`
	Owners    []string `json:"owners"`
	RouteRefs []string `json:"route_refs"`
}

// PruneItem describes one stored record. Key is the hosts owner key or the route
// reference key that --owner and --route-ref accept.
type PruneItem struct {
	Kind        string            `json:"kind"`
	Key         string            `json:"key"`
	RouteRef    *network.RouteRef `json:"route_ref,omitempty"`
	ProfileName string            `json:"profile_name"`
	Directory   string            `json:"directory"`
	Listener    string            `json:"listener"`
	Hosts       []string          `json:"hosts"`
	Status      string            `json:"status"`
	ExposureIDs []string          `json:"exposure_ids"`
}

const (
	PruneOwner      = "hosts_owner"
	PruneActivation = "activation"
	PruneRoute      = "route"
	// pruneNotFound marks a named key with no stored record.
	pruneNotFound = "not_found"
)

type PrunePlan struct {
	Digest      string         `json:"digest"`
	Selection   PruneSelection `json:"selection"`
	HostsOwners []PruneItem    `json:"hosts_owners"`
	Activations []PruneItem    `json:"activations"`
	// Excluded lists records left in place, with the reason.
	Excluded    []PruneItem `json:"excluded"`
	hostsPlan   []hosts.CleanupStep
	activations map[string]network.Activation
}

func (s PruneSelection) named() bool { return len(s.Owners)+len(s.RouteRefs) > 0 }

func (s PruneSelection) normalized() PruneSelection {
	clean := func(values []string) []string {
		out := append([]string{}, values...)
		sort.Strings(out)
		return slices.Compact(out)
	}
	s.Owners, s.RouteRefs = clean(s.Owners), clean(s.RouteRefs)
	return s
}

// argv is the preview command for this selection.
func (s PruneSelection) argv() []string {
	argv := []string{"devtools", "proxy", "prune"}
	if s.Listener != "" {
		argv = append(argv, "--listener", s.Listener)
	}
	for _, key := range s.Owners {
		argv = append(argv, "--owner", key)
	}
	for _, key := range s.RouteRefs {
		argv = append(argv, "--route-ref", key)
	}
	return argv
}

// confirmedOrphan reports states that prove a record has no current owner.
// Unread locations and configurations prove nothing and must be named.
func confirmedOrphan(status OwnershipStatus) bool {
	switch status {
	case OwnershipListenerSuperseded, OwnershipListenerMissing, OwnershipRouteInactive,
		OwnershipRouteUndeclared, OwnershipInstanceMissing, OwnershipGlobalMissing:
		return true
	}
	return false
}

func unconfirmed(status OwnershipStatus) bool {
	switch status {
	case OwnershipLocationMissing, OwnershipConfigUnavailable, OwnershipConfigInvalid, OwnershipUnrecognized:
		return true
	}
	return false
}

func (m Manager) PrunePreview(ctx context.Context, selection PruneSelection, hm hosts.Manager) (PrunePlan, *protocol.Error) {
	selection = selection.normalized()
	ownership, e := m.Ownership(ctx, hm.System)
	if e != nil {
		return PrunePlan{}, e
	}
	st := ownership.state
	owners, e := hm.Owners()
	if e != nil {
		return PrunePlan{}, e
	}
	names, e := profilekey.ReadRegistry(m.Data)
	if e != nil {
		return PrunePlan{}, e
	}
	plan, e := selectRecords(selection, ownership, owners, names)
	if e != nil {
		return plan, e
	}
	selected := map[string]bool{}
	for _, item := range plan.HostsOwners {
		selected[item.Key] = true
	}
	plan.hostsPlan, e = hm.PreviewCleanup(func(owner string) bool { return selected[owner] })
	if e != nil {
		return plan, e
	}
	sources := map[string]string{}
	for _, item := range append(append([]PruneItem{}, plan.HostsOwners...), plan.Activations...) {
		if item.Directory == "" {
			continue
		}
		if p, e := profilekey.ResolveProject(m.Data, item.Directory, ""); e == nil {
			if source, e := p.NetworkSources(); e == nil {
				sources[item.Directory] = source
			}
		}
	}
	plan.Digest = project.Digest(struct {
		Plan    PrunePlan
		State   *ports.State
		Hosts   []hosts.CleanupStep
		Sources map[string]string
	}{plan, st, plan.hostsPlan, sources})
	return plan, nil
}

// selectRecords decides which stored records a prune removes. Queries that
// report orphaned records use the default selection, so they name exactly what
// the suggested command would remove.
func selectRecords(selection PruneSelection, ownership Ownership, owners []hosts.Owner, names profilekey.Registry) (PrunePlan, *protocol.Error) {
	plan := PrunePlan{Selection: selection, HostsOwners: []PruneItem{}, Activations: []PruneItem{}, Excluded: []PruneItem{}, activations: map[string]network.Activation{}}
	st := ownership.state
	var activations []network.Activation
	if st.Network != nil {
		activations = st.Network.Activations
	}
	listenerID := ""
	if selection.Listener != "" {
		if listener := st.Listener(selection.Listener); listener != nil {
			listenerID = listener.ID
		} else if !slices.ContainsFunc(activations, func(a network.Activation) bool { return a.Listener == selection.Listener }) {
			failure := protocol.NewError("listener_not_found", "No listener or stored record uses this name. Preview every orphaned record without --listener.", 3, nil)
			selection.Listener = ""
			failure.Details = map[string]any{"remedies": []protocol.Remedy{protocol.LocalAction(selection.argv(), nil, "Preview every orphaned record.", "read").Remedy(protocol.InvocationContext{})}}
			return plan, failure
		}
	}
	describe := func(kind, key string, ref network.RouteRef) PruneItem {
		item := PruneItem{Kind: kind, Key: key, Hosts: []string{}, ExposureIDs: []string{}}
		if !ref.Valid() {
			return item
		}
		item.RouteRef = &ref
		if ref.Scope == "project" {
			item.ProfileName = names.Resolve(ref.Profile).Name
			if instance := st.ByID(ref.InstanceID); instance != nil {
				item.Directory = instance.Directory
			}
		}
		if st.Network != nil {
			for _, pin := range st.Network.Pins {
				if pin.Route == ref {
					item.ExposureIDs = append(item.ExposureIDs, pin.ID)
				}
			}
		}
		return item
	}
	// place files one record. underlying is its state ignoring any pin.
	place := func(item PruneItem, status, underlying OwnershipStatus, named, removable bool, target *[]PruneItem) bool {
		item.Status = string(status)
		if named {
			removable = status != OwnershipCurrent && status != OwnershipPinned && removable
		} else {
			removable = confirmedOrphan(status) && removable
		}
		switch {
		case removable:
			*target = append(*target, item)
		case named || status == OwnershipPinned && (confirmedOrphan(underlying) || unconfirmed(underlying)) || unconfirmed(status):
			plan.Excluded = append(plan.Excluded, item)
		}
		return removable
	}

	foundOwners, foundRoutes := map[string]bool{}, map[string]bool{}
	// onListener holds routes with a mapping on the filtered listener.
	onListener := map[string]bool{}
	owners = slices.Clone(owners)
	sort.Slice(owners, func(i, j int) bool { return owners[i].Key < owners[j].Key })
	for _, owner := range owners {
		ref, id, parsed := parseHostsOwner(owner.Key)
		routeKey := ""
		if parsed {
			routeKey = ref.Key()
		}
		foundOwners[owner.Key], foundRoutes[routeKey] = true, true
		if selection.Listener != "" {
			if !parsed || id != listenerID {
				continue
			}
			onListener[routeKey] = true
		}
		named := slices.Contains(selection.Owners, owner.Key) || parsed && slices.Contains(selection.RouteRefs, routeKey)
		if selection.named() && !named {
			continue
		}
		item := describe(PruneOwner, owner.Key, ref)
		for _, mapping := range owner.Mappings {
			item.Hosts = append(item.Hosts, mapping.Host)
		}
		status := ownership.ClassifyOwner(owner.Key)
		underlying := status
		if parsed {
			underlying = ownership.mappingOf(ref, id)
			if listener := st.ListenerForID(id); listener != nil {
				item.Listener = listener.Name
			}
		}
		place(item, status, underlying, named, true, &plan.HostsOwners)
	}
	ordered := append([]network.Activation{}, activations...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Route.Key() < ordered[j].Route.Key() })
	for _, activation := range ordered {
		ref := activation.Route
		key := ref.Key()
		foundRoutes[key] = true
		if selection.Listener != "" && activation.Listener != selection.Listener && !onListener[key] {
			continue
		}
		named := slices.Contains(selection.RouteRefs, key)
		if selection.named() && !named {
			continue
		}
		item := describe(PruneActivation, key, ref)
		item.Listener = activation.Listener
		status, underlying := ownership.ClassifyRef(ref), ownership.declarationOf(ref)
		// A declared route keeps its record: it holds the user's proxy down.
		if place(item, status, underlying, named, status != OwnershipRouteInactive, &plan.Activations) {
			plan.activations[key] = activation
		}
	}
	for _, group := range []struct {
		kind  string
		keys  []string
		found map[string]bool
	}{{PruneOwner, selection.Owners, foundOwners}, {PruneRoute, selection.RouteRefs, foundRoutes}} {
		for _, key := range group.keys {
			if !group.found[key] {
				plan.Excluded = append(plan.Excluded, PruneItem{Kind: group.kind, Key: key, Hosts: []string{}, ExposureIDs: []string{}, Status: pruneNotFound})
			}
		}
	}
	return plan, nil
}

func pruneChanged(selection PruneSelection, code string) *protocol.Error {
	message := "The selected records changed. Review them again and confirm with a new request UUID."
	return protocol.NewError(code, message, 3, map[string]any{
		"reason": "hosts_confirmation_changed", "retry": "after_refresh",
		"remedies": []protocol.Remedy{protocol.LocalAction(selection.argv(), nil, "Review the current orphaned records.", "read").Remedy(protocol.InvocationContext{})},
	})
}

// pruneLocks names every recorded route, so none can be prepared mid-apply.
func (m Manager) pruneLocks(hm hosts.Manager) ([]string, *protocol.Error) {
	st, e := m.portStore().Read()
	if e != nil {
		return nil, e
	}
	owners, e := hm.Owners()
	if e != nil {
		return nil, e
	}
	resources := []string{"network-teardown", "hosts-repair"}
	for _, owner := range owners {
		if ref, _, ok := parseHostsOwner(owner.Key); ok {
			resources = append(resources, "route/"+ref.Key())
		}
	}
	if st.Network != nil {
		for _, activation := range st.Network.Activations {
			resources = append(resources, "route/"+activation.Route.Key())
		}
	}
	return resources, nil
}

// Prune applies a reviewed preview. Each phase classifies its records again, so
// a route declared after the preview keeps them, also when a request resumes.
func (m Manager) Prune(ctx context.Context, selection PruneSelection, digest, id string, hm hosts.Manager) (any, *protocol.Error) {
	selection = selection.normalized()
	resources, e := m.pruneLocks(hm)
	if e != nil {
		return nil, e
	}
	return (netops.Store{Data: m.Data}).Apply(ctx, id, struct {
		Action    string
		Selection PruneSelection
		Digest    string
	}{"prune", selection, digest}, resources, func(j *netops.Journal) (result any, problem *protocol.Error) {
		progress := teardownProgress{Done: map[string]bool{}}
		if _, e := j.Get("prune_phases", &progress); e != nil {
			return nil, e
		}
		changed := func() bool {
			return slices.ContainsFunc(progress.Outcomes, func(row map[string]any) bool { return row["changed"] == true })
		}
		record := func(key string, outcomes ...map[string]any) *protocol.Error {
			progress.Done[key] = true
			progress.Outcomes = append(progress.Outcomes, outcomes...)
			return j.Set("prune_phases", progress)
		}
		defer func() {
			if problem != nil && len(progress.Outcomes) > 0 {
				effects := "none"
				if changed() {
					effects = "partial"
				}
				problem = protocol.WithOutcomes(problem, effects, progress.Outcomes...)
			}
		}()
		var plan PrunePlan
		var hostsPlan []hosts.CleanupStep
		var expected map[string]network.Activation
		present, e := j.Get("plan", &plan)
		if e != nil {
			return nil, e
		}
		if !present {
			plan, e = m.PrunePreview(ctx, selection, hm)
			if e != nil {
				return nil, e
			}
			if plan.Digest != digest {
				return nil, pruneChanged(selection, "stale_preview")
			}
			if e := j.Set("hosts_plan_v1", plan.hostsPlan); e != nil {
				return nil, e
			}
			if e := j.Set("expected_activations_v1", plan.activations); e != nil {
				return nil, e
			}
			if e := j.Set("plan", plan); e != nil {
				return nil, e
			}
		}
		for key, value := range map[string]any{"hosts_plan_v1": &hostsPlan, "expected_activations_v1": &expected} {
			if found, e := j.Get(key, value); e != nil {
				return nil, e
			} else if !found {
				return nil, pruneChanged(selection, "stale_preview")
			}
		}
		store := m.portStore()
		// current reads ownership together with the registry stamp it came from.
		current := func() (Ownership, string, *protocol.Error) {
			stamp, e := store.RegistryStamp()
			if e != nil {
				return Ownership{}, "", e
			}
			view, e := m.Ownership(ctx, hm.System)
			return view, stamp, e
		}
		if len(plan.Activations) > 0 && !progress.Done["activations"] {
			view, before, e := current()
			if e != nil {
				return nil, e
			}
			removing := map[network.RouteRef]bool{}
			for _, item := range plan.Activations {
				ref := *item.RouteRef
				switch status := view.ClassifyRef(ref); {
				case status == OwnershipPinned:
					return nil, view.state.RoutePinConflict(ref)
				case view.state.Activation(ref) != nil && string(status) != item.Status:
					return nil, pruneChanged(selection, "request_conflict")
				}
				removing[ref] = true
			}
			outcomes := []map[string]any{}
			if e := store.UpdateWithProof(ctx, func(st *ports.State, stamp string) (bool, *protocol.Error) {
				if stamp != before {
					return false, pruneChanged(selection, "request_conflict")
				}
				if st.Network == nil {
					return false, nil
				}
				kept := []network.Activation{}
				for _, activation := range st.Network.Activations {
					if !removing[activation.Route] {
						kept = append(kept, activation)
						continue
					}
					if activation != expected[activation.Route.Key()] {
						return false, pruneChanged(selection, "request_conflict")
					}
					outcomes = append(outcomes, routeOutcome(activation.Route, "route", "removed", true))
				}
				st.Network.Activations = kept
				return len(outcomes) > 0, nil
			}, func(string) *protocol.Error {
				return record("activations", outcomes...)
			}); e != nil {
				return nil, e
			}
		}
		statuses := map[string]string{}
		for _, item := range plan.HostsOwners {
			statuses[item.Key] = item.Status
		}
		for _, step := range hostsPlan {
			key := "hosts/" + step.Owner
			if progress.Done[key] {
				continue
			}
			view, before, e := current()
			if e != nil {
				return nil, e
			}
			status := view.ClassifyOwner(step.Owner)
			ref, listenerID, parsed := parseHostsOwner(step.Owner)
			if parsed && status == OwnershipPinned {
				return nil, view.state.RoutePinConflict(ref)
			}
			if string(status) != statuses[step.Owner] {
				return nil, pruneChanged(selection, "request_conflict")
			}
			unlock, e := store.LockRegistry(ctx)
			if e != nil {
				return nil, e
			}
			stamp, e := store.RegistryStamp()
			if e == nil && stamp != before {
				e = pruneChanged(selection, "request_conflict")
			}
			var changedHosts bool
			if e == nil {
				result, err := hm.ForRequest(id, "prune", ref, listenerID).Change(ctx, step.Owner, nil, step.Token)
				changedHosts, e = result["changed"] == true, err
			}
			unlock()
			if e != nil {
				if e.Code == "stale_preview" {
					e = pruneChanged(selection, "stale_preview")
				}
				return nil, e
			}
			if e := record(key, map[string]any{"kind": "hosts", "name": step.Owner, "state": "committed", "changed": changedHosts}); e != nil {
				return nil, e
			}
		}
		return map[string]any{"item": plan, "changed": changed()}, nil
	})
}
