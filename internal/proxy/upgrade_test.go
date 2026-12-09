package proxy

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jinyongp/devtools/internal/expose"
	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/netops"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

func TestUpgradeInheritsInterruptedReleasedBuild(t *testing.T) {
	data := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	var daemons sync.WaitGroup
	t.Cleanup(func() { cancel(); daemons.Wait() })
	manager := func(build string) Manager {
		m := Manager{Data: data, Build: build}
		m.Spawn = func(_ string, attempt string) error {
			daemons.Add(1)
			go func() { defer daemons.Done(); _ = m.Serve(ctx, attempt) }()
			return nil
		}
		return m
	}
	old, next := manager(previousHomebrewBuild), manager("0.47.0/next")
	port := freeNetworkPort(t)
	if _, e := old.Configure(ctx, "default", fmt.Sprintf("127.0.0.1:%d", port), "", true, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if _, e := old.NetworkApply(ctx, "start", "default", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	live, err := old.rpc(ctx, "status")
	if err != nil {
		t.Fatal(err)
	}
	state, e := old.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	plan := upgradeProxyPlan{Previous: live.AttemptID, Listeners: []listenerTarget{{Definition: *state.Listener("default"), HTTPPort: port, AttemptID: tasks.ID(), Create: true}}}
	_, e = (netops.Store{Data: data}).Apply(ctx, old.UpgradeRequestID(), proxyUpgradeInput{"proxy-upgrade", old.Build}, []string{"proxy-daemon"}, func(j *netops.Journal) (any, *protocol.Error) {
		if e := j.Set("upgrade", plan); e != nil {
			return nil, e
		}
		if _, e := old.stop(ctx); e != nil {
			return nil, e
		}
		return nil, proxyFailure("proxy_pending")
	})
	if e == nil || e.Code != "proxy_pending" {
		t.Fatal(e)
	}
	if needed, e := next.NeedsUpgrade(ctx); e != nil || !needed {
		t.Fatal(needed, e)
	}
	if _, e := next.UpgradeNetwork(ctx, next.UpgradeRequestID(), hosts.Manager{Data: data, Isolated: true}); e != nil {
		t.Fatal(e)
	}
	if status, e := next.NetworkStatus(ctx, "default"); e != nil || status["running"] != true || status["port"] != float64(port) {
		t.Fatal(status, e)
	}
	if needed, e := next.NeedsUpgrade(ctx); e != nil || needed {
		t.Fatal(needed, e)
	}
}

// After proxy setup, a daemon of the same build still lacks the capability it
// started without. A low-port listener needs a replacement daemon.
func TestSetupReplacesDaemonStartedWithoutBindCapability(t *testing.T) {
	if !requiresBindPrivilege(80, "127.0.0.1") {
		t.Skip("binding port 80 needs no privilege here")
	}
	data := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	var daemons sync.WaitGroup
	t.Cleanup(func() { cancel(); daemons.Wait() })
	manager := func(capable bool) Manager {
		m := Manager{Data: data, Build: "0.55.0/same", lowPortCapability: func() bool { return capable }}
		m.Spawn = func(_ string, attempt string) error {
			daemons.Add(1)
			go func() { defer daemons.Done(); _ = m.Serve(ctx, attempt) }()
			return nil
		}
		return m
	}
	before, after := manager(false), manager(true)
	port := freeNetworkPort(t)
	if _, e := before.Configure(ctx, "default", fmt.Sprintf("127.0.0.1:%d", port), "", true, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if _, e := before.NetworkApply(ctx, "start", "default", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	old, err := before.rpcLive(ctx)
	if err != nil || old.BindCapability == nil || *old.BindCapability {
		t.Fatal("daemon did not report its missing capability", old, err)
	}
	// This build's own upgrade already finished, so its request ID replays.
	if _, e := (netops.Store{Data: data}).Apply(ctx, after.UpgradeRequestID(), proxyUpgradeInput{"proxy-upgrade", after.Build}, []string{"proxy-daemon"}, func(*netops.Journal) (any, *protocol.Error) {
		return map[string]any{"changed": false}, nil
	}); e != nil {
		t.Fatal(e)
	}
	if needed, e := after.NeedsUpgrade(ctx); e != nil || needed {
		t.Fatal("high ports alone replaced the daemon", needed, e)
	}
	// The test process cannot probe port 80; setup would let the CLI bind it.
	configure := after
	configure.PortProbe = func(int) (bool, *protocol.Error) { return true, nil }
	if _, e := configure.Configure(ctx, "low", "127.0.0.1:80", "", true, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if needed, e := before.NeedsUpgrade(ctx); e != nil || needed {
		t.Fatal("an executable without the capability replaced the daemon", needed, e)
	}
	if needed, e := after.NeedsUpgrade(ctx); e != nil || !needed {
		t.Fatal(needed, e)
	}
	id := after.InstalledUpgradeRequestID(ctx)
	if id == after.UpgradeRequestID() {
		t.Fatal("replacement reused the completed build upgrade")
	}
	result, e := after.UpgradeNetwork(ctx, id, hosts.Manager{Data: data, Isolated: true})
	if e != nil || result.(map[string]any)["changed"] != true {
		t.Fatal(result, e)
	}
	live, err := after.rpcLive(ctx)
	if err != nil || live.AttemptID == old.AttemptID || live.BindCapability == nil || !*live.BindCapability {
		t.Fatal("daemon was not replaced", live, err)
	}
	if status, e := after.NetworkStatus(ctx, "default"); e != nil || status["running"] != true || status["port"] != float64(port) {
		t.Fatal("running listener was not restored", status, e)
	}
	if needed, e := after.NeedsUpgrade(ctx); e != nil || needed {
		t.Fatal(needed, e)
	}
}

type upgradeRecoveryProvider struct {
	fakeExposureProvider
	available atomic.Bool
}

func (p *upgradeRecoveryProvider) RecoverStop(_ context.Context, record expose.Record) *protocol.Error {
	if record.Auth && !p.available.Load() {
		return expose.Failure("provider_recovery_required")
	}
	return nil
}

func TestUpgradeReplacesDaemonAndRestoresListenersWithAbandonedPins(t *testing.T) {
	data := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	var daemons sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		daemons.Wait()
	})
	manager := func(build string) Manager {
		return Manager{Build: build}
	}
	old, current := manager("0.40.0/old"), manager("0.45.0/new")
	old.Data, current.Data = data, data
	provider := &upgradeRecoveryProvider{}
	current.ExposureProviders = map[string]expose.Provider{"cloudflared": provider}
	spawn := func(m Manager) func(string, string) error {
		return func(_ string, attempt string) error {
			daemons.Add(1)
			go func() {
				defer daemons.Done()
				_ = m.Serve(ctx, attempt)
			}()
			return nil
		}
	}
	old.Spawn, current.Spawn = spawn(old), spawn(current)
	if _, e := old.Configure(ctx, "default", fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), "", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	p, route := networkRoute(t, old, "app.localhost", "default", freeNetworkPort(t))
	hm := hosts.Manager{Data: old.Data, Isolated: true}
	if _, e := old.RouteUp(ctx, route, p, nil, hm, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	before, err := current.rpc(ctx, "status")
	if err != nil || before.Build != old.Build {
		t.Fatal(before, err)
	}
	store := expose.Store{Data: old.Data}
	if _, e := store.Commitment(ctx, tasks.ID(), "", true); e != nil {
		t.Fatal(e)
	}
	id := tasks.ID()
	record := expose.Record{Public: expose.Public{ID: id, Generation: tasks.ID(), Route: route, Provider: "lan", Listener: "default", State: "starting"}}
	record.Directory = p.Root
	if e := old.portStore().Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
		listener := st.Listener("default")
		record.Pin = network.Pin{ID: id, Route: route, ListenerID: listener.ID, ListenerGeneration: listener.Generation, NetworkDigest: strings.Repeat("a", 64), Port: st.Get(route.InstanceID, "web").Port, Provider: "lan", Service: "web"}
		st.Network.Pins = append(st.Network.Pins, record.Pin)
		return true, nil
	}); e != nil {
		t.Fatal(e)
	}
	if e := store.Write(record); e != nil {
		t.Fatal(e)
	}
	blocked := record
	blocked.ID, blocked.Generation = tasks.ID(), tasks.ID()
	blocked.State, blocked.Daemon, blocked.Provider = "active", before.AttemptID, "cloudflared"
	blocked.Auth, blocked.ProviderOwner, blocked.Identity = true, blocked.Generation, "previous-route"
	blocked.Pin.ID, blocked.Pin.Provider = blocked.ID, blocked.Provider
	if e := old.portStore().Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
		st.Network.Pins = append(st.Network.Pins, blocked.Pin)
		return true, nil
	}); e != nil {
		t.Fatal(e)
	}
	if e := store.Write(blocked); e != nil {
		t.Fatal(e)
	}
	_, _, identity, e := current.exposureIdentity(ctx, route)
	if e != nil {
		t.Fatal(e)
	}
	sibling := blocked
	sibling.ID, sibling.Generation = tasks.ID(), tasks.ID()
	sibling.Auth, sibling.ProviderOwner, sibling.Identity = false, sibling.Generation, identity
	sibling.Pin.ID, sibling.Pin.NetworkDigest = sibling.ID, identity
	if e := old.portStore().Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
		st.Network.Pins = append(st.Network.Pins, sibling.Pin)
		return true, nil
	}); e != nil {
		t.Fatal(e)
	}
	if e := store.Write(sibling); e != nil {
		t.Fatal(e)
	}
	row := func(result any, prior string) map[string]any {
		t.Helper()
		for _, row := range result.(map[string]any)["exposures"].([]map[string]any) {
			if row["id"] == prior {
				return row
			}
		}
		t.Fatalf("missing exposure %s in %v", prior, result)
		return nil
	}
	if e := current.RequireCurrentDaemon(ctx); e == nil || e.Code != "old_daemon_version" {
		t.Fatal(e)
	}
	result, e := current.UpgradeNetwork(ctx, current.UpgradeRequestID(), hm)
	if e != nil {
		t.Fatal(e)
	}
	if blockedRow := row(result, blocked.ID); blockedRow["reason"] != "provider_recovery_required" {
		t.Fatal(blockedRow)
	}
	siblingRow := row(result, sibling.ID)
	restored, ok := siblingRow["item"].(expose.Public)
	if siblingRow["state"] != "restored" || !ok || restored.ID == sibling.ID || provider.starts.Load() != 1 {
		t.Fatal("unrelated provider did not restore exactly once", siblingRow, provider.starts.Load())
	}
	after, err := current.rpc(ctx, "status")
	if err != nil || after.Build != current.Build || after.AttemptID == before.AttemptID {
		t.Fatal(after, err)
	}
	status, e := current.NetworkStatus(ctx, "default")
	if e != nil || status["running"] != true {
		t.Fatal(status, e)
	}
	if rows, e := current.ExposureNavigation(ctx, false, nil); e != nil || len(rows) != 2 {
		t.Fatal(rows, e)
	}
	if st, e := current.portStore().Read(); e != nil || !st.Pinned(route) {
		t.Fatal("provider ownership was released without proof", e)
	}
	provider.available.Store(true)
	result, e = current.UpgradeNetwork(ctx, current.UpgradeRequestID(), hm)
	if e != nil {
		t.Fatal(e)
	}
	if blockedRow := row(result, blocked.ID); blockedRow["state"] != "auth_required" {
		t.Fatal(blockedRow)
	}
	if live, err := current.rpc(ctx, "status"); err != nil || live.AttemptID != after.AttemptID {
		t.Fatal("provider retry replaced the restored daemon", live, err)
	}
	if siblingRow := row(result, sibling.ID); siblingRow["state"] != "restored" || provider.starts.Load() != 1 {
		t.Fatal("provider retry launched a duplicate sibling", siblingRow, provider.starts.Load())
	}
	if _, e := current.ExposeStop(ctx, restored.ID, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if st, e := current.portStore().Read(); e != nil || st.Pinned(route) {
		t.Fatal("settled exposures still own the route", e)
	}
	// An earlier daemon can already have been replaced outside the upgrade
	// process. Its abandoned startup still needs reconciliation.
	if e := current.portStore().Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
		st.Network.Pins = append(st.Network.Pins, record.Pin)
		return true, nil
	}); e != nil {
		t.Fatal(e)
	}
	if e := (expose.Store{Data: current.Data}).Write(record); e != nil {
		t.Fatal(e)
	}
	result, e = current.UpgradeNetwork(ctx, tasks.ID(), hm)
	if e != nil || result.(map[string]any)["changed"] != true {
		t.Fatal(result, e)
	}
	if st, e := current.portStore().Read(); e != nil || st.Pinned(route) {
		t.Fatal("current daemon left an abandoned exposure pinned", e)
	}
	if live, err := current.rpc(ctx, "status"); err != nil || live.AttemptID != after.AttemptID {
		t.Fatal("local repair replaced the current daemon", live, err)
	}
}
