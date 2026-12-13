package proxy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

type pruneFixture struct {
	t    *testing.T
	m    Manager
	hm   hosts.Manager
	path string
	// decline makes the next hosts write fail as a refused approval would.
	decline  int
	listener string
	dirs     map[string]string
	refs     map[string]network.RouteRef
}

func newPruneFixture(t *testing.T) *pruneFixture {
	t.Helper()
	f := &pruneFixture{t: t, m: Manager{Data: t.TempDir()}, path: filepath.Join(t.TempDir(), "hosts"), dirs: map[string]string{}, refs: map[string]network.RouteRef{}}
	if err := os.WriteFile(f.path, []byte("127.0.0.1 localhost\n10.0.0.1 mine.test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	system := hosts.System{Path: f.path}
	f.hm = hosts.Manager{Data: f.m.Data, System: system, Run: func(ctx context.Context, _ string, input any, _ bool) *protocol.Error {
		if f.decline > 0 {
			f.decline--
			return protocol.NewError("permission_required", "declined", 3, nil)
		}
		return system.Apply(ctx, input.(hosts.Request))
	}}
	store := f.m.portStore()
	if _, e := store.ConfigureListener(context.Background(), "default", fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), "", false); e != nil {
		t.Fatal(e)
	}
	st, e := store.Read()
	if e != nil {
		t.Fatal(e)
	}
	f.listener = st.Listener("default").ID
	return f
}

// checkout registers a project that declares the named hosts-backed proxies.
func (f *pruneFixture) checkout(profile string, names ...string) {
	f.t.Helper()
	dir := f.t.TempDir()
	f.dirs[profile] = dir
	f.declare(profile, names...)
	p, e := project.Resolve(dir, "")
	if e != nil {
		f.t.Fatal(e)
	}
	f.dirs[profile] = p.Root
	register(f.t, f.m.portStore(), profile, p.Root, nil, freeNetworkPort(f.t))
}

func (f *pruneFixture) declare(profile string, names ...string) {
	f.t.Helper()
	config := fmt.Sprintf("profile=%q\n[ports.web]\nport=4100\n", profile)
	for _, name := range names {
		config += fmt.Sprintf("[proxies.%s]\nhost='%s-%s.test'\nport='web'\ndns='hosts'\n", name, profile, name)
	}
	if err := os.WriteFile(filepath.Join(f.dirs[profile], project.Filename), []byte(config), 0600); err != nil {
		f.t.Fatal(err)
	}
}

// record stores a hosts owner and, unless mode is empty, an activation.
func (f *pruneFixture) record(profile, name, mode string) network.RouteRef {
	f.t.Helper()
	st, e := f.m.portStore().Read()
	if e != nil {
		f.t.Fatal(e)
	}
	var instance string
	for _, i := range st.Instances {
		if i.Profile == profile {
			instance = i.ID
		}
	}
	ref := network.RouteRef{Scope: "project", Profile: profile, InstanceID: instance, Proxy: name}
	f.refs[profile+"/"+name] = ref
	if _, e := f.hm.Change(context.Background(), ref.Key()+"/"+f.listener, []hosts.Mapping{{Host: profile + "-" + name + ".test", Address: "127.0.0.1"}}, ""); e != nil {
		f.t.Fatal(e)
	}
	if mode == "" {
		return ref
	}
	digest := project.Digest(ref)
	if e := f.m.portStore().Update(context.Background(), func(st *ports.State) (bool, *protocol.Error) {
		a := network.Activation{Route: ref, Mode: mode}
		if mode == "active" {
			a.Host, a.Listener, a.DNS = profile+"-"+name+".test", "default", "hosts"
			a.ConfigDigest, a.SourceDigest, a.NetworkDigest = digest, digest, digest
		}
		return true, st.SetActivation(a)
	}); e != nil {
		f.t.Fatal(e)
	}
	return ref
}

func (f *pruneFixture) body() string {
	body, err := os.ReadFile(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(body)
}

func (f *pruneFixture) preview(selection PruneSelection) PrunePlan {
	f.t.Helper()
	plan, e := f.m.PrunePreview(context.Background(), selection, f.hm)
	if e != nil {
		f.t.Fatal(e)
	}
	return plan
}

func (f *pruneFixture) apply(plan PrunePlan, id string) (any, *protocol.Error) {
	return f.m.Prune(context.Background(), plan.Selection, plan.Digest, id, f.hm)
}

func pruneSummary(items []PruneItem) string {
	rows := []string{}
	for _, item := range items {
		name := item.Key
		if item.RouteRef != nil && item.RouteRef.Scope == "project" {
			name = item.RouteRef.Profile + "/" + item.RouteRef.Proxy
		}
		rows = append(rows, name+"="+item.Status)
	}
	return strings.Join(rows, " ")
}

func TestPruneRemovesOnlyConfirmedOrphans(t *testing.T) {
	f := newPruneFixture(t)
	f.checkout("main", "cur", "applied", "off", "old")
	f.checkout("other", "app")
	f.checkout("gone", "lost")
	f.checkout("broken", "bad")
	f.record("main", "cur", "active")
	f.record("main", "applied", "") // proxy hosts apply without proxy up
	off := f.record("main", "off", "disabled")
	old := f.record("main", "old", "active")
	f.record("other", "app", "active")
	lost := f.record("gone", "lost", "active")
	bad := f.record("broken", "bad", "active")
	f.declare("main", "cur", "applied", "off")
	if err := os.RemoveAll(f.dirs["gone"]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dirs["broken"], project.Filename), []byte("profile = ["), 0600); err != nil {
		t.Fatal(err)
	}

	plan := f.preview(PruneSelection{})
	if got := pruneSummary(plan.HostsOwners); got != "main/off=route_inactive main/old=route_undeclared" {
		t.Fatal("owners", got)
	}
	if got := pruneSummary(plan.Activations); got != "main/old=route_undeclared" || plan.HostsOwners[1].Directory != f.dirs["main"] {
		t.Fatal("activations", got)
	}
	if got := pruneSummary(plan.Excluded); got != "broken/bad=config_invalid gone/lost=location_missing broken/bad=config_invalid gone/lost=location_missing" {
		t.Fatal("excluded", got)
	}
	if _, e := f.apply(plan, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	body := f.body()
	for host, want := range map[string]bool{"mine.test": true, "main-cur.test": true, "main-applied.test": true, "other-app.test": true, "gone-lost.test": true, "broken-bad.test": true, "main-off.test": false, "main-old.test": false} {
		if strings.Contains(body, host) != want {
			t.Error(host, body)
		}
	}
	st, e := f.m.portStore().Read()
	if e != nil || st.Activation(old) != nil || st.Activation(off) == nil || st.Activation(lost) == nil || st.Activation(bad) == nil || st.Activation(f.refs["main/cur"]) == nil {
		t.Fatal("activations", st.Network.Activations, e)
	}
	// A later, unrelated hosts change does not bring the removed lines back.
	change, e := f.hm.PreviewChange(f.refs["main/cur"].Key()+"/"+f.listener, []hosts.Mapping{{Host: "main-cur.test", Address: "127.0.0.1"}})
	if e != nil || change["changed"] != false {
		t.Fatal(change, e)
	}

	// Unconfirmed records go only when named.
	named := f.preview(PruneSelection{Owners: []string{lost.Key() + "/" + f.listener, "global/x"}, RouteRefs: []string{bad.Key(), f.refs["main/cur"].Key(), off.Key()}})
	if got := pruneSummary(named.HostsOwners); got != "broken/bad=config_invalid gone/lost=location_missing" {
		t.Fatal("named owners", got)
	}
	if got := pruneSummary(named.Activations); got != "broken/bad=config_invalid" {
		t.Fatal("named activations", got)
	}
	if got := pruneSummary(named.Excluded); got != "main/cur=current main/cur=current main/off=route_inactive global/x=not_found" {
		t.Fatal("named exclusions", got)
	}
	if _, e := f.apply(named, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if body := f.body(); strings.Contains(body, "gone-lost.test") || strings.Contains(body, "broken-bad.test") || !strings.Contains(body, "main-cur.test") {
		t.Fatal(body)
	}
}

func TestPruneKeepsRedeclaredAndPinnedRoutesAndResumes(t *testing.T) {
	f := newPruneFixture(t)
	f.checkout("main", "one", "two")
	f.record("main", "one", "active")
	two := f.record("main", "two", "active")
	f.declare("main")

	// Declared again after the preview: nothing changes.
	plan := f.preview(PruneSelection{})
	f.declare("main", "one")
	before := f.body()
	if _, e := f.apply(plan, tasks.ID()); e == nil || e.Code != "stale_preview" || f.body() != before {
		t.Fatal(e)
	}
	f.declare("main")

	// A refused approval leaves a pending change that the same request resumes.
	plan = f.preview(PruneSelection{Listener: "default"})
	id := tasks.ID()
	f.decline = 1
	if _, e := f.apply(plan, id); e == nil || e.Code != "permission_required" || e.Details["effects"] != "partial" {
		t.Fatal(e)
	}
	// Declared again while the request was interrupted: its mapping stays.
	f.declare("main", "one", "two")
	if _, e := f.apply(plan, id); e == nil || e.Code != "request_conflict" || !strings.Contains(f.body(), "main-one.test") {
		t.Fatal(e)
	}
	f.declare("main")
	if _, e := f.apply(plan, id); e != nil {
		t.Fatal(e)
	}
	if body := f.body(); strings.Contains(body, "main-one.test") || strings.Contains(body, "main-two.test") {
		t.Fatal(body)
	}
	result, e := f.apply(plan, id)
	if e != nil || result.(map[string]any)["replayed"] != true {
		t.Fatal(result, e)
	}

	// An exposure pin protects an undeclared route.
	f.declare("main", "two")
	f.record("main", "two", "active")
	f.declare("main")
	exposure := tasks.ID()
	if e := f.m.portStore().Update(context.Background(), func(st *ports.State) (bool, *protocol.Error) {
		listener := st.Listener("default")
		st.Network.Pins = append(st.Network.Pins, network.Pin{ID: exposure, Route: two, ListenerID: listener.ID, ListenerGeneration: listener.Generation, NetworkDigest: project.Digest(two), Port: st.Get(two.InstanceID, "web").Port, Provider: "lan", Service: "web"})
		return true, nil
	}); e != nil {
		t.Fatal(e)
	}
	pinned := f.preview(PruneSelection{})
	if len(pinned.HostsOwners)+len(pinned.Activations) != 0 || pruneSummary(pinned.Excluded) != "main/two=pinned main/two=pinned" || pinned.Excluded[0].ExposureIDs[0] != exposure {
		t.Fatal(pinned)
	}
	if _, e := f.m.PrunePreview(context.Background(), PruneSelection{Listener: "typo"}, f.hm); e == nil || e.Code != "listener_not_found" {
		t.Fatal(e)
	}
}
