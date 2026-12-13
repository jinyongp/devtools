package proxy

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/tasks"
)

func TestUpstreamErrorsSelectsListenersAndNamesRoutes(t *testing.T) {
	m := liveNetworkManager(t)
	ctx := context.Background()
	for _, listener := range []string{"default", "preview"} {
		if _, e := m.Configure(ctx, listener, fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), "", false, tasks.ID()); e != nil {
			t.Fatal(e)
		}
	}
	_, ref := networkRoute(t, m, "app.localhost", "default", freeNetworkPort(t))
	state, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	primary, preview := state.Listener("default").ID, state.Listener("preview").ID

	if report, e := m.UpstreamErrors(ctx, "", false); e != nil || report.Available || report.Items != nil {
		t.Fatalf("without a snapshot: %+v %v", report, e)
	}
	if _, e := m.UpstreamErrors(ctx, "missing", false); e == nil || e.Code != "listener_not_found" {
		t.Fatalf("unknown listener: %v", e)
	}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	entry := func(pool, listener, route, category string, count uint64, age int) UpstreamEntry {
		return UpstreamEntry{UpstreamKey: UpstreamKey{Pool: pool, ListenerID: listener, Route: route, Port: 3000, Category: category}, Count: count, LastSeen: base.Add(-time.Duration(age) * time.Second)}
	}
	snapshot := UpstreamSnapshot{SchemaVersion: upstreamSchemaVersion, StartedAt: base, WrittenAt: base, Dropped: 2, Entries: []UpstreamEntry{
		entry(UpstreamPoolListener, primary, ref.Key(), UpstreamBackendStatus, 4, 0),
		entry(UpstreamPoolListener, primary, ref.Key(), UpstreamConnectionReset, 1, 20),
		entry(UpstreamPoolExposure, primary, "global/removed", UpstreamConnectionRefused, 2, 10),
		entry(UpstreamPoolLegacy, "", ref.Key(), UpstreamOther, 1, 30),
		entry(UpstreamPoolListener, preview, "global/preview", UpstreamConnectionRefused, 5, 0),
		entry(UpstreamPoolListener, preview, "global/preview", UpstreamClientCanceled, 7, 0),
	}}
	if err := m.write(upstreamSnapshotFile, snapshot); err != nil {
		t.Fatal(err)
	}

	report, e := m.UpstreamErrors(ctx, "", false)
	if e != nil || !report.Available || report.Dropped != 2 || report.OtherFailures != 5 {
		t.Fatalf("default listener: %+v %v", report, e)
	}
	got := ""
	for _, item := range report.Items {
		got += fmt.Sprintf("%s:%t ", item.Category, item.IsFailure)
	}
	if got != "connection_refused:true connection_reset:true other:true backend_status:false " {
		t.Fatalf("order = %q", got)
	}
	if removed := report.Items[0]; removed.Host != nil || removed.Listener == nil || *removed.Listener != "default" {
		t.Fatalf("removed route = %+v", removed)
	}
	if named := report.Items[1]; named.Host == nil || *named.Host != "app.localhost" || named.Proxy == nil || *named.Proxy != "app" {
		t.Fatalf("declared route = %+v", named)
	}

	report, e = m.UpstreamErrors(ctx, "preview", false)
	if e != nil || len(report.Items) != 2 || report.OtherFailures != 4 {
		t.Fatalf("preview listener: %+v %v", report, e)
	}
	report, e = m.UpstreamErrors(ctx, "", true)
	if e != nil || len(report.Items) != 6 || report.OtherFailures != 0 {
		t.Fatalf("all listeners: %+v %v", report, e)
	}
}
