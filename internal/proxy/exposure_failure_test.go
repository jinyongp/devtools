package proxy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jinyongp/devtools/internal/expose"
	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

func shareGlobalRoute(t *testing.T, m Manager, name, provider, alias, request string) (expose.Public, *protocol.Error) {
	t.Helper()
	st, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	result, e := m.ExposeStart(t.Context(), ExposureRequest{Route: st.GlobalRoute(name).Ref(), Provider: provider, Alias: alias, NoAuth: true, RequestID: request}, project.Context{}, nil, hosts.Manager{Data: m.Data, Isolated: true})
	if e != nil {
		return expose.Public{}, e
	}
	return result.(map[string]any)["item"].(expose.Public), nil
}

func addGlobalRoutes(t *testing.T, m Manager, address string, names ...string) {
	t.Helper()
	if _, e := m.Configure(t.Context(), "default", address, "", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") }))
	t.Cleanup(backend.Close)
	for i, name := range names {
		port := backend.Listener.Addr().(*net.TCPAddr).Port
		if i > 0 {
			port = freeNetworkPort(t)
		}
		if _, e := m.AddGlobal(t.Context(), name, port, name+".localhost", "", "auto", tasks.ID()); e != nil {
			t.Fatal(e)
		}
	}
}

// expectExposures requires exactly these exposures and no other pin or origin
// reservation.
func expectExposures(t *testing.T, m Manager, when string, ids ...string) {
	t.Helper()
	items, e := m.ExposureList(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	st, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	var found, pinned, reserved []string
	for _, item := range items {
		if item.State != "active" {
			t.Fatalf("%s: exposure left as %s (%s)", when, item.State, item.Reason)
		}
		found = append(found, item.ID)
	}
	for _, pin := range st.Network.Pins {
		pinned = append(pinned, pin.ID)
	}
	for _, r := range st.Reservations {
		if strings.HasPrefix(r.Name, "origin.") {
			reserved = append(reserved, r.Name)
		}
	}
	if fmt.Sprint(found) != fmt.Sprint(ids) || fmt.Sprint(pinned) != fmt.Sprint(ids) || len(reserved) > len(ids) {
		t.Fatalf("%s: exposures %v, pins %v, origins %v; want %v", when, found, pinned, reserved, ids)
	}
}

// takePorts occupies every port right after it was observed to be free, as
// another program does between the check and the daemon opening the port.
func takePorts(t *testing.T, taken *[]int) func(int) (bool, *protocol.Error) {
	return func(port int) (bool, *protocol.Error) {
		l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", itoa(port)))
		if err != nil {
			return false, nil
		}
		t.Cleanup(func() { l.Close() })
		*taken = append(*taken, port)
		return true, nil
	}
}

func TestExposureMovesToAnotherOriginWhenItsPortIsTaken(t *testing.T) {
	m := liveNetworkManager(t)
	provider := &fakeExposureProvider{}
	m.ExposureProviders["cloudflared"] = provider
	addGlobalRoutes(t, m, net.JoinHostPort("127.0.0.1", itoa(freeNetworkPort(t))), "app")
	var taken []int
	starting := m
	starting.PortProbe = takePorts(t, &taken)
	item, e := shareGlobalRoute(t, starting, "app", "cloudflared", "", tasks.ID())
	if e != nil {
		t.Fatal(e.Code, e)
	}
	if len(taken) != 1 || item.State != "active" || item.OriginPort == taken[0] || item.OriginPort < 34000 || item.OriginPort > 39999 {
		t.Fatalf("taken %v, item %+v", taken, item)
	}
	expectExposures(t, m, "after start", item.ID)
	st, _ := m.portStore().Read()
	if r := st.Reservation("origin." + strings.ReplaceAll(item.ID, "-", "")); r == nil || r.Port != item.OriginPort {
		t.Fatalf("reservation %+v does not name origin port %d", r, item.OriginPort)
	}
	request, _ := http.NewRequest("GET", network.BackendURL(item.OriginPort), nil)
	request.Host = "public.example"
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatal(response.Status)
	}
	if _, e := m.ExposeStop(t.Context(), item.ID, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if st, _ := m.portStore().Read(); len(st.Network.Pins) != 0 || st.Reservation("origin."+strings.ReplaceAll(item.ID, "-", "")) != nil {
		t.Fatal("stopped exposure kept its pin or reservation")
	}
}

func TestExposureWithoutAnyOriginPortLeavesNothing(t *testing.T) {
	m := liveNetworkManager(t)
	provider := &fakeExposureProvider{}
	m.ExposureProviders["cloudflared"] = provider
	serving := m
	serving.PortProbe = func(int) (bool, *protocol.Error) { return false, nil }
	ctx, cancel := context.WithCancel(context.Background())
	var daemon sync.WaitGroup
	t.Cleanup(func() { cancel(); daemon.Wait() })
	m.Spawn = func(_ string, id string) error {
		daemon.Add(1)
		go func() { defer daemon.Done(); _ = serving.Serve(ctx, id) }()
		return nil
	}
	addGlobalRoutes(t, m, net.JoinHostPort("127.0.0.1", itoa(freeNetworkPort(t))), "app")
	if _, e := m.NetworkApply(t.Context(), "start", "", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	var taken []int
	starting := m
	starting.PortProbe = takePorts(t, &taken)
	request := tasks.ID()
	for range 2 {
		if _, e := shareGlobalRoute(t, starting, "app", "cloudflared", "", request); e == nil || e.Code != "port_in_use" {
			t.Fatal(e)
		}
		expectExposures(t, m, "after the refused start")
	}
	if len(taken) != 1 || provider.starts.Load() != 0 {
		t.Fatalf("taken %v, provider starts %d", taken, provider.starts.Load())
	}
}

// A move that fails after choosing its port must not record that port: release
// compares the two and would refuse to free the reservation.
func TestFailedOriginMoveCanStillBeReleased(t *testing.T) {
	m := liveNetworkManager(t)
	addGlobalRoutes(t, m, net.JoinHostPort("127.0.0.1", itoa(freeNetworkPort(t))), "app")
	busy, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	st, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	id, ref, port := tasks.ID(), st.GlobalRoute("app").Ref(), busy.Addr().(*net.TCPAddr).Port
	record := expose.Record{Public: expose.Public{ID: id, Generation: tasks.ID(), Route: ref, State: "starting", Provider: "cloudflared", OriginPort: port}, Reservation: "origin." + strings.ReplaceAll(id, "-", "")}
	listener := st.Listener(network.DefaultListener)
	record.Pin = network.Pin{ID: id, Route: ref, ListenerID: listener.ID, ListenerGeneration: listener.Generation, NetworkDigest: project.Digest("fixture"), Port: port, Provider: "cloudflared"}
	if e := m.portStore().Update(t.Context(), func(st *ports.State) (bool, *protocol.Error) { return st.Reference(record.Reservation, port) }); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	interrupted, tried := m, 0
	interrupted.PortProbe = func(port int) (bool, *protocol.Error) {
		tried = port
		cancel()
		return true, nil
	}
	moved := record
	if socket, e := (&networkRuntime{ctx: ctx, manager: interrupted}).bindOrigin(&moved); e == nil || socket != nil {
		t.Fatal("interrupted move succeeded", socket, e)
	}
	free, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", itoa(tried)))
	if err != nil {
		t.Fatal("failed move kept its socket", err)
	}
	free.Close()
	if released, e := m.releaseExposure(t.Context(), moved); e != nil || !released {
		t.Fatal("reservation is stranded", released, e)
	}
}

func TestRefusedLANAliasReleasesItsRoute(t *testing.T) {
	m := liveNetworkManager(t)
	addGlobalRoutes(t, m, net.JoinHostPort("0.0.0.0", itoa(freeNetworkPort(t))), "one", "two")
	first, e := shareGlobalRoute(t, m, "one", "lan", "shared.local", tasks.ID())
	if e != nil {
		t.Fatal(e)
	}
	request := tasks.ID()
	for range 2 {
		if _, e := shareGlobalRoute(t, m, "two", "lan", "shared.local", request); e == nil || e.Code != "host_conflict" {
			t.Fatal(e)
		}
		expectExposures(t, m, "after the refused alias", first.ID)
	}
	if _, e := m.ExposeStop(t.Context(), first.ID, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	second, e := shareGlobalRoute(t, m, "two", "lan", "shared.local", request)
	if e != nil || second.State != "active" {
		t.Fatal("the same request did not start once the alias was free", second, e)
	}
}

func TestExposureLeavesNothingWhenItsListenerCannotStart(t *testing.T) {
	m := liveNetworkManager(t)
	port := freeNetworkPort(t)
	addGlobalRoutes(t, m, net.JoinHostPort("0.0.0.0", itoa(port)), "app")
	// An active route is not prepared again, so only the exposure's own
	// listener start meets the busy port.
	st, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	if _, e := m.RouteUp(t.Context(), st.GlobalRoute("app").Ref(), project.Context{}, nil, hosts.Manager{Data: m.Data, Isolated: true}, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if _, e := m.NetworkApply(t.Context(), "stop", "", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	busy, err := net.Listen("tcp4", net.JoinHostPort("0.0.0.0", itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	request := tasks.ID()
	for range 2 {
		if _, e := shareGlobalRoute(t, m, "app", "lan", "", request); e == nil || e.Code != "port_in_use" {
			t.Fatal(e)
		}
		expectExposures(t, m, "after the listener failed")
	}
	busy.Close()
	item, e := shareGlobalRoute(t, m, "app", "lan", "", request)
	if e != nil || item.State != "active" {
		t.Fatal("the same request did not start once the port was free", item, e)
	}
	expectExposures(t, m, "after the retry", item.ID)
}
