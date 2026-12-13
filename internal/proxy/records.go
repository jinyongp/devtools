package proxy

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/protocol"
)

// OwnerRecord is one recorded hosts owner and who it belongs to.
type OwnerRecord struct {
	Owner          string          `json:"owner"`
	Hosts          []string        `json:"hosts"`
	Classification OwnershipStatus `json:"classification"`
}

// RecordCount counts stored network records by kind.
type RecordCount struct {
	HostsOwners int `json:"hosts_owners"`
	Activations int `json:"activations"`
}

func (c RecordCount) Total() int { return c.HostsOwners + c.Activations }

// Action is the one line and one command shown for orphaned records. source
// names what left them, such as "removed routes".
func (c RecordCount) Action(source string, invocation protocol.InvocationContext) protocol.Remedy {
	parts := []string{}
	add := func(count int, one, many string) {
		if count == 1 {
			parts = append(parts, "1 "+one)
		} else if count > 1 {
			parts = append(parts, fmt.Sprintf("%d %s", count, many))
		}
	}
	add(c.HostsOwners, "hosts entry", "hosts entries")
	add(c.Activations, "activation record", "activation records")
	verb := "remain"
	if c.Total() == 1 {
		verb = "remains"
	}
	message := fmt.Sprintf("%s from %s %s. Preview removing orphaned proxy records.", strings.Join(parts, " and "), source, verb)
	return protocol.LocalAction([]string{"devtools", "proxy", "prune"}, nil, message, "read").Remedy(invocation)
}

// MissingLocation is an instance whose directory is gone while proxy records
// still name it. A moved checkout looks the same as a deleted one, so these
// records are not orphans.
type MissingLocation struct {
	InstanceID  string
	ProfileName string
	Directory   string
	RouteRefs   []string
}

// MoveAction keeps the records by updating the instance's directory. Public
// guidance omits argv until the new directory is supplied, so the message
// carries the instance selector.
func (l MissingLocation) MoveAction(invocation protocol.InvocationContext) protocol.Remedy {
	argv := []string{"devtools", "instance", "move", "id:" + l.InstanceID, "--profile", l.ProfileName, "--dir"}
	message := fmt.Sprintf("Proxy records name the missing directory %s. If the checkout moved, run instance move id:%s --profile %s --dir with its new directory.", l.Directory, l.InstanceID, l.ProfileName)
	return protocol.LocalAction(argv, []string{"new project directory"}, message, "value_write").Remedy(invocation)
}

// PruneAction previews removing the records of a checkout that was deleted.
func (l MissingLocation) PruneAction(invocation protocol.InvocationContext) protocol.Remedy {
	argv := []string{"devtools", "proxy", "prune"}
	for _, key := range l.RouteRefs {
		argv = append(argv, "--route-ref", key)
	}
	message := fmt.Sprintf("If %s was deleted, preview removing its proxy records.", l.Directory)
	return protocol.LocalAction(argv, nil, message, "read").Remedy(invocation)
}

// StoredRecords is one reading of the stored route records for queries. It
// changes nothing.
type StoredRecords struct {
	// Owners lists every recorded hosts owner with its classification.
	Owners []OwnerRecord
	// Missing lists instances with records whose directory is not found.
	Missing []MissingLocation
	// Blocked reports a pending hosts change. Prune cannot remove hosts
	// mappings until it is recovered, so it is not suggested.
	Blocked bool

	ownership Ownership
	orphans   []PruneItem
}

// StoredRecords reads the stored records and decides which are orphaned.
func (m Manager) StoredRecords(ctx context.Context, hm hosts.Manager) (StoredRecords, *protocol.Error) {
	out := StoredRecords{Owners: []OwnerRecord{}}
	ownership, e := m.Ownership(ctx, hm.System)
	if e != nil {
		return out, e
	}
	owners, e := hm.Owners()
	if e != nil {
		return out, e
	}
	pending, e := hm.Pending()
	if e != nil {
		return out, e
	}
	names, e := profilekey.ReadRegistry(m.Data)
	if e != nil {
		return out, e
	}
	plan, e := selectRecords(PruneSelection{}.normalized(), ownership, owners, names)
	if e != nil {
		return out, e
	}
	out.ownership = ownership
	out.orphans = append(append(out.orphans, plan.HostsOwners...), plan.Activations...)
	out.Blocked = pending && len(plan.HostsOwners) > 0

	missing := map[string]*MissingLocation{}
	record := func(key string) {
		if key == "" {
			return
		}
		// The key starts with scope, profile and instance.
		parts := strings.Split(key, "/")
		if parts[0] != "project" {
			return
		}
		instance := ownership.state.ByID(parts[2])
		if instance == nil || ownership.instances[instance.ID] != StatusLocationMissing || instance.Profile != parts[1] {
			return
		}
		location := missing[instance.ID]
		if location == nil {
			location = &MissingLocation{InstanceID: instance.ID, ProfileName: names.Resolve(instance.Profile).Name, Directory: instance.Directory}
			missing[instance.ID] = location
		}
		if !slices.Contains(location.RouteRefs, key) {
			location.RouteRefs = append(location.RouteRefs, key)
		}
	}
	sort.Slice(owners, func(i, j int) bool { return owners[i].Key < owners[j].Key })
	for _, owner := range owners {
		row := OwnerRecord{Owner: owner.Key, Hosts: []string{}, Classification: ownership.ClassifyOwner(owner.Key)}
		for _, mapping := range owner.Mappings {
			row.Hosts = append(row.Hosts, mapping.Host)
		}
		out.Owners = append(out.Owners, row)
		if ref, _, ok := parseHostsOwner(owner.Key); ok {
			record(ref.Key())
		}
	}
	if ownership.state.Network != nil {
		for _, activation := range ownership.state.Network.Activations {
			if activation.Mode == "active" {
				record(activation.Route.Key())
			}
		}
	}
	for _, location := range missing {
		sort.Strings(location.RouteRefs)
		out.Missing = append(out.Missing, *location)
	}
	sort.Slice(out.Missing, func(i, j int) bool { return out.Missing[i].InstanceID < out.Missing[j].InstanceID })
	return out, nil
}

// Orphans counts the records proxy prune removes by default.
func (r StoredRecords) Orphans() RecordCount {
	return r.count(func(PruneItem) bool { return true })
}

// OrphansOf limits Orphans to the given instances; none selects nothing.
func (r StoredRecords) OrphansOf(instances ...string) RecordCount {
	return r.count(func(item PruneItem) bool {
		return item.RouteRef != nil && slices.Contains(instances, item.RouteRef.InstanceID)
	})
}

// OrphansOfProfile limits Orphans to one profile storage name.
func (r StoredRecords) OrphansOfProfile(profile string) RecordCount {
	return r.count(func(item PruneItem) bool {
		return item.RouteRef != nil && item.RouteRef.Profile == profile
	})
}

func (r StoredRecords) count(selected func(PruneItem) bool) RecordCount {
	var count RecordCount
	if r.Blocked {
		return count
	}
	for _, item := range r.orphans {
		if !selected(item) {
			continue
		}
		if item.Kind == PruneOwner {
			count.HostsOwners++
		} else {
			count.Activations++
		}
	}
	return count
}

// UnusedListeners names listeners that no declared route, active record or
// exposure uses. Nothing is reported while any declaration cannot be read.
// Teardown remains the only way to remove one.
func (r StoredRecords) UnusedListeners() map[string]bool {
	out := map[string]bool{}
	state := r.ownership.state
	if state == nil || state.Network == nil || len(r.ownership.instances) > 0 {
		return out
	}
	used := map[string]bool{}
	for _, item := range r.ownership.routes {
		used[item.EffectiveListener()] = true
	}
	for _, activation := range state.Network.Activations {
		if activation.Mode == "active" {
			used[activation.Listener] = true
		}
	}
	for _, listener := range state.Network.Listeners {
		if !used[listener.Name] && !state.ListenerPinned(listener.ID) {
			out[listener.Name] = true
		}
	}
	return out
}
