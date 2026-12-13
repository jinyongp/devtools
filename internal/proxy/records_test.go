package proxy

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/tasks"
)

func (f *pruneFixture) stored() StoredRecords {
	f.t.Helper()
	records, e := f.m.StoredRecords(context.Background(), f.hm)
	if e != nil {
		f.t.Fatal(e)
	}
	return records
}

// Queries count exactly what the default prune removes, and never an
// unconfirmed record or a mapping that a pending hosts change blocks.
func TestStoredRecordsCountWhatPruneRemoves(t *testing.T) {
	f := newPruneFixture(t)
	f.checkout("main", "cur", "old")
	f.checkout("gone", "lost")
	f.checkout("broken", "bad")
	f.record("main", "cur", "active")
	old := f.record("main", "old", "active")
	lost := f.record("gone", "lost", "active")
	f.record("broken", "bad", "active")
	f.declare("main", "cur")
	if err := os.RemoveAll(f.dirs["gone"]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dirs["broken"], project.Filename), []byte("profile = ["), 0600); err != nil {
		t.Fatal(err)
	}
	spare := f.m.portStore()
	if _, e := spare.ConfigureListener(context.Background(), "spare", "127.0.0.1:45871", "", false); e != nil {
		t.Fatal(e)
	}

	records := f.stored()
	plan := f.preview(PruneSelection{})
	if got := records.Orphans(); got != (RecordCount{HostsOwners: len(plan.HostsOwners), Activations: len(plan.Activations)}) || got != (RecordCount{1, 1}) {
		t.Fatal(got, pruneSummary(plan.HostsOwners), pruneSummary(plan.Activations))
	}
	if records.OrphansOf(old.InstanceID) != (RecordCount{1, 1}) || records.OrphansOf(lost.InstanceID).Total() != 0 || records.OrphansOf().Total() != 0 || records.OrphansOfProfile("gone").Total() != 0 {
		t.Fatal(records.OrphansOf(old.InstanceID), records.OrphansOf(lost.InstanceID))
	}
	if len(records.Missing) != 1 || records.Missing[0].InstanceID != lost.InstanceID || !slices.Equal(records.Missing[0].RouteRefs, []string{lost.Key()}) {
		t.Fatal(records.Missing)
	}
	// An unread declaration might use any listener.
	if unused := records.UnusedListeners(); len(unused) != 0 {
		t.Fatal(unused)
	}
	f.declare("broken", "bad")
	f.checkoutDirectory("gone")
	f.declare("gone", "lost")
	if unused := f.stored().UnusedListeners(); len(unused) != 1 || !unused["spare"] {
		t.Fatal(unused)
	}

	// A refused write leaves a pending change that blocks hosts removal.
	f.decline = 1
	if _, e := f.apply(f.preview(PruneSelection{}), tasks.ID()); e == nil {
		t.Fatal("expected a refused write")
	}
	if blocked := f.stored(); !blocked.Blocked || blocked.Orphans().Total() != 0 || len(blocked.Owners) == 0 {
		t.Fatal(blocked.Orphans(), blocked.Owners)
	}
}

func (f *pruneFixture) checkoutDirectory(profile string) {
	f.t.Helper()
	if err := os.MkdirAll(f.dirs[profile], 0700); err != nil {
		f.t.Fatal(err)
	}
}

func TestActivationDriftNamesChangedDeclarations(t *testing.T) {
	definition := project.Proxy{Host: "app.localhost", Port: "web"}
	host := "app.localhost"
	item := Item{Listener: network.DefaultListener, Host: &host}
	recorded := network.Activation{Mode: "active", Listener: network.DefaultListener, Host: host, DNS: "auto", ConfigDigest: project.Digest(definition)}
	for name, test := range map[string]struct {
		change func(*network.Activation)
		want   []string
	}{
		"unchanged":          {func(*network.Activation) {}, nil},
		"listener":           {func(a *network.Activation) { a.Listener, a.ConfigDigest = "other", "" }, []string{"listener"}},
		"host and dns":       {func(a *network.Activation) { a.Host, a.DNS = "old.localhost", "hosts" }, []string{"host", "dns"}},
		"another field":      {func(a *network.Activation) { a.ConfigDigest = "" }, []string{"config"}},
		"environment backed": {func(a *network.Activation) { a.Host, a.EnvironmentBacked = "old.localhost", true }, nil},
		"disabled":           {func(a *network.Activation) { *a = network.Activation{Mode: "disabled"} }, nil},
	} {
		activation := recorded
		test.change(&activation)
		if got := activationDrift(&activation, definition, item); !slices.Equal(got, test.want) {
			t.Error(name, got)
		}
	}
	if activationDrift(nil, definition, item) != nil {
		t.Error("unrecorded route has drift")
	}
}
