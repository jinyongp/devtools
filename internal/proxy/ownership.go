package proxy

import (
	"context"
	"strings"

	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/protocol"
)

// OwnershipStatus describes whether a stored route reference or hosts owner key
// still belongs to a current declaration. A state that cannot be confirmed
// (location or configuration) is never reported as an abandoned record.
type OwnershipStatus string

const (
	OwnershipCurrent            OwnershipStatus = "current"
	OwnershipListenerSuperseded OwnershipStatus = "listener_superseded"
	OwnershipListenerMissing    OwnershipStatus = "listener_missing"
	OwnershipRouteInactive      OwnershipStatus = "route_inactive"
	OwnershipRouteUndeclared    OwnershipStatus = "route_undeclared"
	OwnershipInstanceMissing    OwnershipStatus = "instance_missing"
	OwnershipGlobalMissing      OwnershipStatus = "global_missing"
	OwnershipLocationMissing    OwnershipStatus = "location_missing"
	OwnershipConfigUnavailable  OwnershipStatus = "config_unavailable"
	OwnershipConfigInvalid      OwnershipStatus = "config_invalid"
	OwnershipPinned             OwnershipStatus = "pinned"
	OwnershipUnrecognized       OwnershipStatus = "unrecognized"
)

// EffectiveListener is the listener that serves this route: the current
// declaration, or the activation for environment-backed routes. The router and
// every cleanup selection use this value.
func (i Item) EffectiveListener() string { return network.ListenerName(i.Listener) }

// Ownership is one reading of the registry together with the declarations
// resolved against it.
type Ownership struct {
	state *ports.State
	// routes holds the references that currently resolve to a declaration.
	routes map[string]Item
	// instances holds why an instance's declarations could not be read.
	instances map[string]string
}

// Ownership reads the registry and current declarations without changing them.
func (m Manager) Ownership(ctx context.Context, system hosts.System) (Ownership, *protocol.Error) {
	resolver := m.resolver()
	resolver.hostSystem = system
	var snapshot routeSnapshot
	items, e := resolver.list(ctx, "", &snapshot)
	if e != nil {
		return Ownership{}, e
	}
	view := Ownership{state: snapshot.state, routes: map[string]Item{}, instances: map[string]string{}}
	for _, item := range items {
		if item.Kind == "instance" {
			view.instances[item.InstanceID] = item.Status
		} else if ref := item.Ref(); ref.Valid() {
			view.routes[ref.Key()] = item
		}
	}
	return view, nil
}

// ClassifyRef decides who owns a stored route reference.
func (o Ownership) ClassifyRef(ref network.RouteRef) OwnershipStatus {
	if !ref.Valid() {
		return OwnershipUnrecognized
	}
	if o.state.Pinned(ref) {
		return OwnershipPinned
	}
	return o.declarationOf(ref)
}

// declarationOf is ClassifyRef without the pin, which hides whether the
// record it protects is still declared.
func (o Ownership) declarationOf(ref network.RouteRef) OwnershipStatus {
	_, declared := o.routes[ref.Key()]
	if ref.Scope == "global" {
		if !declared {
			return OwnershipGlobalMissing
		}
	} else {
		instance := o.state.ByID(ref.InstanceID)
		if instance == nil {
			return OwnershipInstanceMissing
		}
		if instance.Profile != ref.Profile {
			return OwnershipUnrecognized
		}
		if !declared {
			switch o.instances[instance.ID] {
			case "":
				return OwnershipRouteUndeclared
			case StatusLocationMissing:
				return OwnershipLocationMissing
			case StatusConfigUnavailable:
				return OwnershipConfigUnavailable
			default:
				// Includes a directory that now declares another profile or
				// root; that does not confirm the route was removed.
				return OwnershipConfigInvalid
			}
		}
	}
	if activation := o.state.Activation(ref); activation != nil && activation.Mode == "disabled" {
		return OwnershipRouteInactive
	}
	return OwnershipCurrent
}

// ClassifyOwner decides who owns a hosts owner key: a route reference followed
// by the ID of the listener the mapping was prepared for.
func (o Ownership) ClassifyOwner(key string) OwnershipStatus {
	ref, listenerID, ok := parseHostsOwner(key)
	if !ok {
		return OwnershipUnrecognized
	}
	if o.state.Pinned(ref) {
		return OwnershipPinned
	}
	return o.mappingOf(ref, listenerID)
}

// mappingOf is ClassifyOwner for a parsed key, without the pin.
func (o Ownership) mappingOf(ref network.RouteRef, listenerID string) OwnershipStatus {
	status := o.declarationOf(ref)
	if status == OwnershipUnrecognized {
		return status
	}
	// Listener IDs are never reused, so this mapping is dead whatever the
	// declaration says.
	if o.state.ListenerForID(listenerID) == nil {
		return OwnershipListenerMissing
	}
	if status != OwnershipCurrent && status != OwnershipRouteInactive {
		return status
	}
	listener := o.state.Listener(o.routes[ref.Key()].EffectiveListener())
	if listener == nil || listener.ID != listenerID {
		return OwnershipListenerSuperseded
	}
	// A declared route may own a mapping it never activated (proxy hosts
	// apply), so only an explicit deactivation makes it inactive.
	return status
}

func parseHostsOwner(key string) (network.RouteRef, string, bool) {
	parts := strings.Split(key, "/")
	var ref network.RouteRef
	switch {
	case len(parts) == 5 && parts[0] == "project":
		ref = network.RouteRef{Scope: "project", Profile: parts[1], InstanceID: parts[2], Proxy: parts[3]}
	case len(parts) == 3 && parts[0] == "global":
		ref = network.RouteRef{Scope: "global", RouteID: parts[1]}
	default:
		return network.RouteRef{}, "", false
	}
	listenerID := parts[len(parts)-1]
	return ref, listenerID, ref.Valid() && protocol.ValidUUID(listenerID)
}
