package proxy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

func TestOwnershipClassification(t *testing.T) {
	ctx := context.Background()
	m := Manager{Data: t.TempDir()}
	store := m.portStore()
	// instance registers a checkout whose configuration declares app and web.
	instance := func(profile string, listener string) (ports.Instance, string) {
		dir := t.TempDir()
		config := fmt.Sprintf("profile=%q\n[ports.web]\nport=4100\n[proxies.app]\nhost='%s.localhost'\nport='web'\n[proxies.moved]\nhost='moved-%s.localhost'\nport='web'\nlistener=%q\n", profile, profile, profile, listener)
		if err := os.WriteFile(filepath.Join(dir, project.Filename), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		p, e := project.Resolve(dir, "")
		if e != nil {
			t.Fatal(e)
		}
		return register(t, store, profile, p.Root, nil, freeNetworkPort(t)), p.Root
	}
	main, _ := instance("main", "other")
	gone, goneDir := instance("gone", "default")
	broken, brokenDir := instance("broken", "default")
	absent := "0123456789abcdef0123456789abcdef"
	ref := func(i ports.Instance, name string) network.RouteRef {
		return network.RouteRef{Scope: "project", Profile: i.Profile, InstanceID: i.ID, Proxy: name}
	}
	current, former := network.RouteRef{}, network.RouteRef{}
	for _, name := range []string{"default", "other"} {
		if _, e := store.ConfigureListener(ctx, name, fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), "", false); e != nil {
			t.Fatal(e)
		}
	}
	current, former = ref(main, "app"), ref(main, "former")
	pinned := ref(main, "moved")
	global := network.GlobalRoute{ID: tasks.ID(), Name: "shared", Host: "shared.localhost", Listener: "default", DNS: "auto"}
	global.Reservation = ports.GlobalReservation(global.ID)
	listeners := map[string]string{}
	if e := store.Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
		if _, e := st.Reference(global.Reservation, freeNetworkPort(t)); e != nil {
			return false, e
		}
		st.Network.Routes = append(st.Network.Routes, global)
		for _, l := range st.Network.Listeners {
			listeners[l.Name] = l.ID
		}
		return true, st.SetActivation(network.Activation{Route: global.Ref(), Mode: "disabled"})
	}); e != nil {
		t.Fatal(e)
	}
	activate := func(r network.RouteRef) {
		t.Helper()
		if e := store.Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
			digest := project.Digest(r)
			return true, st.SetActivation(network.Activation{Route: r, Mode: "active", Host: "a.localhost", Listener: "default", DNS: "auto", ConfigDigest: digest, SourceDigest: digest, NetworkDigest: digest})
		}); e != nil {
			t.Fatal(e)
		}
	}
	activate(current)
	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, project.Filename), []byte("profile = ["), 0600); err != nil {
		t.Fatal(err)
	}

	pin := func(pins func(*ports.State) []network.Pin) {
		t.Helper()
		if e := store.Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
			st.Network.Pins = pins(st)
			return true, nil
		}); e != nil {
			t.Fatal(e)
		}
	}
	pin(func(st *ports.State) []network.Pin {
		return []network.Pin{{ID: tasks.ID(), Route: pinned, ListenerID: listeners["other"], ListenerGeneration: st.Listener("other").Generation, NetworkDigest: project.Digest(pinned), Port: st.Get(main.ID, "web").Port, Provider: "lan", Service: "web"}}
	})
	system := hosts.System{Path: filepath.Join(t.TempDir(), "hosts")}
	view, e := m.Ownership(ctx, system)
	if e != nil {
		t.Fatal(e)
	}

	owner := func(r network.RouteRef, listener string) string { return r.Key() + "/" + listener }
	missingListener := tasks.ID()
	for _, test := range []struct {
		name string
		ref  network.RouteRef
		want OwnershipStatus
	}{
		{"declared", current, OwnershipCurrent},
		{"disabled", global.Ref(), OwnershipRouteInactive},
		{"undeclared", former, OwnershipRouteUndeclared},
		{"instance", network.RouteRef{Scope: "project", Profile: "main", InstanceID: absent, Proxy: "app"}, OwnershipInstanceMissing},
		{"global", network.RouteRef{Scope: "global", RouteID: tasks.ID()}, OwnershipGlobalMissing},
		{"location", ref(gone, "app"), OwnershipLocationMissing},
		{"invalid", ref(broken, "app"), OwnershipConfigInvalid},
		{"pinned", pinned, OwnershipPinned},
		{"unrecognized", network.RouteRef{Scope: "project"}, OwnershipUnrecognized},
		{"foreign profile", network.RouteRef{Scope: "project", Profile: "other", InstanceID: main.ID, Proxy: "app"}, OwnershipUnrecognized},
	} {
		if got := view.ClassifyRef(test.ref); got != test.want {
			t.Errorf("ref %s: %s, want %s", test.name, got, test.want)
		}
	}
	view.instances[broken.ID] = StatusConfigUnavailable
	if got := view.ClassifyRef(ref(broken, "app")); got != OwnershipConfigUnavailable {
		t.Errorf("unreadable configuration: %s", got)
	}
	for _, test := range []struct {
		name, key string
		want      OwnershipStatus
	}{
		{"current", owner(current, listeners["default"]), OwnershipCurrent},
		{"superseded", owner(current, listeners["other"]), OwnershipListenerSuperseded},
		{"listener missing", owner(current, missingListener), OwnershipListenerMissing},
		{"missing listener of an unreadable location", owner(ref(gone, "app"), missingListener), OwnershipListenerMissing},
		{"unreadable location", owner(ref(gone, "app"), listeners["default"]), OwnershipLocationMissing},
		{"undeclared", owner(former, listeners["default"]), OwnershipRouteUndeclared},
		{"disabled", owner(global.Ref(), listeners["default"]), OwnershipRouteInactive},
		{"pinned", owner(pinned, listeners["other"]), OwnershipPinned},
		{"short key", current.Key(), OwnershipUnrecognized},
		{"bad listener id", owner(current, "listener"), OwnershipUnrecognized},
	} {
		if got := view.ClassifyOwner(test.key); got != test.want {
			t.Errorf("owner %s: %s, want %s", test.name, got, test.want)
		}
	}
	pin(func(*ports.State) []network.Pin { return []network.Pin{} })
	if view, e = m.Ownership(ctx, system); e != nil {
		t.Fatal(e)
	}
	// proxy hosts apply owns a mapping for a declared route that was never up.
	if got := view.ClassifyOwner(owner(pinned, listeners["other"])); got != OwnershipCurrent {
		t.Errorf("owner without an activation: %s", got)
	}
}
