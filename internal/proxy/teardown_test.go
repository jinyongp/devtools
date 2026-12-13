package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/ca"
	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
	"github.com/jinyongp/devtools/internal/truststore"
)

func TestSelectedTeardownPreservesSharedCAAndUntrustFailurePreservesKey(t *testing.T) {
	m := liveNetworkManager(t)
	ctx := context.Background()
	hm := hosts.Manager{Data: m.Data, Isolated: true}
	ports := map[string]int{}
	for _, name := range []string{"first", "second"} {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
		defer backend.Close()
		port := backend.Listener.Addr().(*net.TCPAddr).Port
		ports[name] = freeNetworkPort(t)
		if _, e := m.Configure(ctx, name, fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), fmt.Sprintf("127.0.0.1:%d", ports[name]), false, tasks.ID()); e != nil {
			t.Fatal(e)
		}
		if _, e := m.AddGlobal(ctx, name, port, name+".localhost", name, "auto", tasks.ID()); e != nil {
			t.Fatal(e)
		}
		st, _ := m.portStore().Read()
		if _, e := m.RouteUp(ctx, st.GlobalRoute(name).Ref(), project.Context{}, nil, hm, tasks.ID()); e != nil {
			t.Fatal(e)
		}
	}
	a, e := (ca.Store{Data: m.Data}).Read()
	if e != nil {
		t.Fatal(e)
	}
	fingerprint := a.Fingerprint()
	plan, e := m.TeardownPreview(ctx, TeardownSelection{Listener: "first"}, hm)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := m.Teardown(ctx, plan.Selection, plan.Digest, tasks.ID(), hm, TeardownTrust{}); e != nil {
		t.Fatal(e)
	}
	a, e = (ca.Store{Data: m.Data}).Read()
	if e != nil || a.Fingerprint() != fingerprint {
		t.Fatal("shared CA changed", e)
	}
	st, e := m.portStore().Read()
	if e != nil || st.Listener("first") != nil || st.Listener("second") == nil || st.GlobalRoute("first") == nil || st.Activation(st.GlobalRoute("first").Ref()).Mode != "disabled" {
		t.Fatal("selected teardown lost declaration or other listener", e)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(a.PEM())
	transport := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "second.localhost"}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: time.Second}
	req, _ := http.NewRequest("GET", fmt.Sprintf("https://127.0.0.1:%d/", ports["second"]), nil)
	req.Host = "second.localhost"
	response, err := client.Do(req)
	if err != nil {
		t.Fatal("surviving TLS handshake failed", err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal(response.Status)
	}
	plan, e = m.TeardownPreview(ctx, TeardownSelection{All: true, RemoveCA: true}, hm)
	if e != nil {
		t.Fatal(e)
	}
	id := tasks.ID()
	untrustCalls := 0
	trust := TeardownTrust{Untrust: func(context.Context, *ca.Authority) *protocol.Error {
		untrustCalls++
		if _, e := (ca.Store{Data: m.Data}).Read(); e != nil {
			t.Fatal("key deleted before untrust", e)
		}
		return protocol.NewError("permission_required", "authorization unavailable", 3, nil)
	}}
	if _, e := m.Teardown(ctx, plan.Selection, plan.Digest, id, hm, trust); e == nil || e.Code != "permission_required" {
		t.Fatal(e)
	}
	if _, e := (ca.Store{Data: m.Data}).Read(); e != nil {
		t.Fatal("failed untrust lost key", e)
	}
	trust.Untrust = func(context.Context, *ca.Authority) *protocol.Error { untrustCalls++; return nil }
	trust.Check = func(context.Context, *ca.Authority) (truststore.TrustStatus, *protocol.Error) {
		return truststore.TrustStatus{}, nil
	}
	if _, e := m.Teardown(ctx, plan.Selection, plan.Digest, id, hm, trust); e == nil || e.Code != "untrust_unconfirmed" {
		t.Fatal(e)
	}
	trust.Check = func(context.Context, *ca.Authority) (truststore.TrustStatus, *protocol.Error) {
		return truststore.TrustStatus{Known: true}, nil
	}
	if _, e := m.Teardown(ctx, plan.Selection, plan.Digest, id, hm, trust); e != nil {
		t.Fatal(e)
	}
	if _, e := (ca.Store{Data: m.Data}).Read(); e == nil || e.Code != "ca_not_found" || untrustCalls != 3 {
		t.Fatal("CA removal did not reconcile", untrustCalls, e)
	}
}

// A route declared away from a listener keeps serving when that listener is
// torn down, although its saved activation still names the removed listener.
func TestTeardownSelectsRoutesByEffectiveListener(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0600); err != nil {
		t.Fatal(err)
	}
	system := hosts.System{Path: path}
	m := liveNetworkFixture(t, nil, system)
	hm := hosts.Manager{Data: m.Data, System: system, Run: func(ctx context.Context, _ string, input any, _ bool) *protocol.Error {
		return system.Apply(ctx, input.(hosts.Request))
	}}
	defaultPort := freeNetworkPort(t)
	if _, e := m.Configure(ctx, "default", fmt.Sprintf("127.0.0.1:%d", defaultPort), "", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if _, e := m.Configure(ctx, "L", fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer backend.Close()
	backendPort := backend.Listener.Addr().(*net.TCPAddr).Port
	dir := t.TempDir()
	declare := func(proxies string) project.Context {
		config := fmt.Sprintf("profile='demo'\n[ports.web]\nport=%d\n%s", backendPort, proxies)
		if err := os.WriteFile(filepath.Join(dir, project.Filename), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		p, e := project.Resolve(dir, "")
		if e != nil {
			t.Fatal(e)
		}
		return p
	}
	p := declare("[proxies.app]\nhost='app.test'\nport='web'\nlistener='L'\ndns='hosts'\n" +
		"[proxies.stray]\nhost='stray.localhost'\nport='web'\nlistener='L'\n" +
		"[proxies.old]\nhost='old.localhost'\nport='web'\nlistener='L'\n")
	instance := register(t, m.portStore(), p.Profile, p.Root, nil, backendPort)
	ref := func(name string) network.RouteRef {
		return network.RouteRef{Scope: "project", Profile: p.Profile, InstanceID: instance.ID, Proxy: name}
	}
	for _, name := range []string{"app", "stray", "old"} {
		if _, e := m.RouteUp(ctx, ref(name), p, nil, hm, tasks.ID()); e != nil {
			t.Fatal(name, e)
		}
	}
	if _, e := m.NetworkApply(ctx, "start", "default", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	p = declare("[proxies.app]\nhost='app.localhost'\nport='web'\n" +
		"[proxies.stray]\nhost='stray.localhost'\nport='web'\nlistener='unconfigured'\n")
	serve := func() int {
		t.Helper()
		client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/", defaultPort), nil)
		req.Host = "app.localhost"
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if status := serve(); status != 200 {
		t.Fatal("route is not served by its declared listener", status)
	}
	type detail struct {
		Ref       network.RouteRef `json:"route_ref"`
		Profile   string           `json:"profile_name"`
		Directory string           `json:"directory"`
		Status    string           `json:"status"`
		Listener  string           `json:"effective_listener"`
		Reason    string           `json:"reason"`
	}
	explain := func(plan TeardownPlan) (details []detail, orphaned []network.RouteRef) {
		t.Helper()
		body, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		var public struct {
			Details  []detail           `json:"route_details"`
			Orphaned []network.RouteRef `json:"orphaned_routes"`
		}
		if err := json.Unmarshal(body, &public); err != nil {
			t.Fatal(err)
		}
		return public.Details, public.Orphaned
	}

	plan, e := m.TeardownPreview(ctx, TeardownSelection{Listener: "L"}, hm)
	if e != nil {
		t.Fatal(e)
	}
	if len(plan.Routes) != 1 || plan.Routes[0] != ref("old") {
		t.Fatal("selected routes served elsewhere", plan.Routes)
	}
	details, orphaned := explain(plan)
	want := detail{ref("old"), "demo", instance.Directory, "route_undeclared", "", "activation_record"}
	if len(details) != 1 || details[0] != want || len(orphaned) != 1 || orphaned[0] != ref("old") {
		t.Fatal("orphan was not explained", details, orphaned)
	}
	if _, e := m.Teardown(ctx, plan.Selection, plan.Digest, tasks.ID(), hm, TeardownTrust{}); e != nil {
		t.Fatal(e)
	}
	if status := serve(); status != 200 {
		t.Fatal("teardown stopped a route on another listener", status)
	}
	body, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(body), "app.test") {
		t.Fatal("removed listener kept its hosts mapping", string(body), err)
	}
	st, e := m.portStore().Read()
	if e != nil || st.Listener("L") != nil || st.Activation(ref("app")).Listener != "L" || st.Activation(ref("old")).Mode != "disabled" {
		t.Fatal("unexpected activations", st.Network.Activations, e)
	}
	// The next activation works although the saved one names a removed listener.
	if _, e := m.RouteUp(ctx, ref("app"), p, nil, hm, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if status := serve(); status != 200 {
		t.Fatal(status)
	}

	// stray still records L. --all must disable it or the CA stays referenced.
	plan, e = m.TeardownPreview(ctx, TeardownSelection{All: true, RemoveCA: true}, hm)
	if e != nil {
		t.Fatal(e)
	}
	details, orphaned = explain(plan)
	if len(details) != 2 || details[0].Ref != ref("app") || details[0].Status != "ready" || details[0].Listener != "default" ||
		details[1].Ref != ref("stray") || details[1].Listener != "unconfigured" || details[1].Reason != "all" || len(orphaned) != 0 {
		t.Fatal("unexpected --all selection", details, orphaned)
	}
	trust := TeardownTrust{
		Untrust: func(context.Context, *ca.Authority) *protocol.Error { return nil },
		Check: func(context.Context, *ca.Authority) (truststore.TrustStatus, *protocol.Error) {
			return truststore.TrustStatus{Known: true}, nil
		},
	}
	if _, e := m.Teardown(ctx, plan.Selection, plan.Digest, tasks.ID(), hm, trust); e != nil {
		t.Fatal(e)
	}
	if _, e := (ca.Store{Data: m.Data}).Read(); e == nil || e.Code != "ca_not_found" {
		t.Fatal("CA was not removed", e)
	}
}

func TestTeardownRejectsDriftAndIsolatedSharedTrustMutation(t *testing.T) {
	m := liveNetworkManager(t)
	ctx := context.Background()
	hm := hosts.Manager{Data: m.Data, Isolated: true}
	if _, e := m.Configure(ctx, "default", fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), "", false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	plan, e := m.TeardownPreview(ctx, TeardownSelection{All: true, RemoveCA: true}, hm)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := m.Configure(ctx, "new", fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	if _, e := m.Teardown(ctx, plan.Selection, plan.Digest, tasks.ID(), hm, TeardownTrust{}); e == nil || e.Code != "stale_preview" {
		t.Fatal(e)
	}
	m.IsolatedRoot = t.TempDir()
	if _, e := m.Teardown(ctx, plan.Selection, plan.Digest, tasks.ID(), hm, TeardownTrust{}); e == nil || e.Code != "isolated_operation_not_allowed" {
		t.Fatal(e)
	}
}
