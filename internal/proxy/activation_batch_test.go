package proxy

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

func TestBatchPreparationReusesPinnedActivationAndRestartsStoppedListener(t *testing.T) {
	m := liveNetworkManager(t)
	ctx := context.Background()
	if _, e := m.Configure(ctx, "default", fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), "", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	p, ref := networkRoute(t, m, "batch.localhost", "default", 31001)
	hm := hosts.Manager{Data: m.Data, Isolated: true}
	if _, e := m.RouteUp(ctx, ref, p, nil, hm, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	st, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	a := *st.Activation(ref)
	if _, e := m.RouteDown(ctx, ref, hm, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if _, e := m.ActivateProjectBatch(ctx, p, []network.Activation{a}, hm, tasks.ID(), true); e == nil || e.Code != "network_snapshot_changed" {
		t.Fatal(e)
	}
	if _, e := m.ActivateProjectBatch(ctx, p, []network.Activation{a}, hm, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if _, e := m.NetworkApply(ctx, "stop", "default", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if _, e := m.ActivateProjectBatch(ctx, p, []network.Activation{a}, hm, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	status, e := m.NetworkStatus(ctx, "default")
	if e != nil || status["running"] != true {
		t.Fatal(status, e)
	}
	if e := m.portStore().Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
		l := st.Listener("default")
		st.Network.Pins = append(st.Network.Pins, network.Pin{ID: tasks.ID(), Route: ref, Service: "web", ListenerID: l.ID, ListenerGeneration: l.Generation, NetworkDigest: a.NetworkDigest, Port: 31001, Provider: "cloudflared"})
		return true, nil
	}); e != nil {
		t.Fatal(e)
	}
	if _, e := m.ActivateProjectBatch(ctx, p, []network.Activation{a}, hm, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	a.Host = "changed.localhost"
	if _, e := m.ActivateProjectBatch(ctx, p, []network.Activation{a}, hm, tasks.ID()); e == nil || e.Code != "pinned" {
		t.Fatal(e)
	}
}

func TestBatchPreparationPreservesPinnedImplicitRoute(t *testing.T) {
	m := liveNetworkManager(t)
	ctx := context.Background()
	if _, e := m.Configure(ctx, "default", fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), "", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	p, ref := networkRoute(t, m, "implicit.localhost", "default", 31002)
	st, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	source, e := p.NetworkSources()
	if e != nil {
		t.Fatal(e)
	}
	a, e := BuildProjectActivation(st, ref, p.Proxies["app"], "implicit.localhost", source, false)
	if e != nil {
		t.Fatal(e)
	}
	if e := m.portStore().Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
		l := st.Listener("default")
		st.Network.Pins = append(st.Network.Pins, network.Pin{ID: tasks.ID(), Route: ref, Service: "web", ListenerID: l.ID, ListenerGeneration: l.Generation, NetworkDigest: a.NetworkDigest, Port: 31002, Provider: "cloudflared"})
		return true, nil
	}); e != nil {
		t.Fatal(e)
	}
	if _, e := m.ActivateProjectBatch(ctx, p, []network.Activation{a}, hosts.Manager{Data: m.Data, Isolated: true}, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	st, e = m.portStore().Read()
	if e != nil || st.Activation(ref) != nil || !st.ActivationMatches(a) {
		t.Fatal(st, e)
	}
}

// proxy up prepares a route the same way a run does: a missing named listener
// is created on a free loopback port instead of failing the request.
func TestRouteUpCreatesMissingNamedListener(t *testing.T) {
	m := liveNetworkManager(t)
	ctx := context.Background()
	p, ref := networkRoute(t, m, "auto.localhost", "preview", 31004)
	hm := hosts.Manager{Data: m.Data, Isolated: true}
	if _, e := m.RouteUp(ctx, ref, p, nil, hm, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	st, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	l := st.Listener("preview")
	if l == nil || l.HTTPHost != "127.0.0.1" || l.HTTPSReservation != "" {
		t.Fatalf("listener = %#v", l)
	}
	if a := st.Activation(ref); a == nil || a.Listener != "preview" {
		t.Fatalf("activation = %#v", a)
	}
}

// Operations outside project preparation do not create listeners. Their failure
// must name the missing listener and the command that registers it, and that
// registration must let the same route prepare.
func TestMissingNamedListenerNamesRegistration(t *testing.T) {
	m := liveNetworkManager(t)
	ctx := context.Background()
	p, ref := networkRoute(t, m, "named.localhost", "preview", 31003)
	source, e := p.NetworkSources()
	if e != nil {
		t.Fatal(e)
	}
	st, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	_, e = BuildProjectActivation(st, ref, p.Proxies["app"], "named.localhost", source, false)
	if e == nil || e.Code != "listener_not_found" || !strings.Contains(e.Message, `"preview"`) || !strings.Contains(e.Message, "devtools proxy configure --listener preview --http-address") {
		t.Fatalf("missing listener failure = %#v", e)
	}
	if _, e := m.Configure(ctx, "preview", fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), "", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if st, e = m.portStore().Read(); e != nil {
		t.Fatal(e)
	}
	if a, e := BuildProjectActivation(st, ref, p.Proxies["app"], "named.localhost", source, false); e != nil || a.Listener != "preview" {
		t.Fatal(a, e)
	}
}
