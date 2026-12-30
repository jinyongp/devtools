package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/expose"
	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

// slowProbeProvider answers a health check only when the test lets it.
type slowProbeProvider struct {
	answer          chan bool
	probes, running atomic.Int32
	overlapped      atomic.Bool
}

func (p *slowProbeProvider) Start(context.Context, expose.Record, string) (expose.ProviderSession, *protocol.Error) {
	return p, nil
}
func (p *slowProbeProvider) URL() string                          { return "https://public.example" }
func (p *slowProbeProvider) Owner() string                        { return "slow-owned-session" }
func (p *slowProbeProvider) Stop(context.Context) *protocol.Error { return nil }
func (p *slowProbeProvider) Alive(ctx context.Context) bool {
	p.probes.Add(1)
	if p.running.Add(1) > 1 {
		p.overlapped.Store(true)
	}
	defer p.running.Add(-1)
	select {
	case alive := <-p.answer:
		return alive
	case <-ctx.Done():
		return false
	}
}

func TestSlowProviderCheckKeepsExposure(t *testing.T) {
	m := liveNetworkManager(t)
	ctx := context.Background()
	provider := &slowProbeProvider{answer: make(chan bool)}
	m.ExposureProviders["cloudflared"] = provider
	if _, e := m.Configure(ctx, "default", fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), fmt.Sprintf("127.0.0.1:%d", freeNetworkPort(t)), false, tasks.ID()); e != nil {
		t.Fatal(e)
	}
	networkRoute(t, m, "app.localhost", "default", freeNetworkPort(t))
	st, e := m.portStore().Read()
	if e != nil {
		t.Fatal(e)
	}
	instance := st.Instances[0]
	p, e := project.Resolve(instance.Directory, "")
	if e != nil {
		t.Fatal(e)
	}
	ref := network.RouteRef{Scope: "project", Profile: "app", InstanceID: instance.ID, Proxy: "app"}
	result, e := m.ExposeStart(ctx, ExposureRequest{Route: ref, Provider: "cloudflared", Auth: "reader:probe-canary", RequestID: tasks.ID()}, p, nil, hosts.Manager{Data: m.Data, Isolated: true})
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(result)
	var started struct {
		Item expose.Public `json:"item"`
	}
	if err := json.Unmarshal(raw, &started); err != nil {
		t.Fatal(err)
	}
	record := func() expose.Record {
		t.Helper()
		r, e := (expose.Store{Data: m.Data}).Read(started.Item.ID)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	eventually := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for", what)
			}
		}
	}
	eventually("the first check", func() bool { return provider.probes.Load() == 1 })
	// Two more checks fall due while this one is still waiting.
	time.Sleep(2200 * time.Millisecond)
	if r := record(); r.State != "active" || provider.probes.Load() != 1 || provider.overlapped.Load() {
		t.Fatalf("slow check: state=%s reason=%s probes=%d", r.State, r.Reason, provider.probes.Load())
	}
	request, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/", started.Item.OriginPort), nil)
	request.Host = "public.example"
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal("the exposure stopped serving:", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatal(response.Status)
	}
	provider.answer <- true
	eventually("the next check", func() bool { return provider.probes.Load() == 2 })
	provider.answer <- false
	eventually("the exposure to end", func() bool { return record().Reason == "provider_unavailable" })
}

// Shutting down interrupts a check. That says nothing about the provider.
func TestInterruptedProviderCheckIsIgnored(t *testing.T) {
	x := &exposureRuntime{provider: &slowProbeProvider{answer: make(chan bool)}, record: expose.Record{Public: expose.Public{State: "active"}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	x.probe(ctx)
	if !x.active() || x.probing.Load() {
		t.Fatal("an interrupted check changed the exposure")
	}
}
