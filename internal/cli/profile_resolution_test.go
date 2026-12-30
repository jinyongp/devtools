package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/protocol"
)

func TestRenamedProfileHostsLabelsPreserveRecoveryIdentity(t *testing.T) {
	app := testApp(t)
	t.Chdir(privateTempDir(t))
	if err := os.WriteFile("devtools.toml", []byte("profile='arbiter'\n[ports.web]\nrange=[45101,45199]\n[proxies.payment]\nhost='payment.test'\nport='web'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) string {
		t.Helper()
		code, out, diagnostic := invoke(t, app, "", args...)
		if code != 0 {
			t.Fatalf("%v: %d %s %s", args, code, out, diagnostic)
		}
		return out
	}
	call("port", "allocate", "web")
	profiles, _ := app.dataDirectory()
	path := filepath.Join(privateTempDir(t), "hosts")
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0640); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	m := hosts.Manager{Data: filepath.Dir(profiles), System: hosts.System{Path: path}}
	ref := network.RouteRef{Scope: "project", Profile: "arbiter", InstanceID: strings.Repeat("a", 32), Proxy: "payment"}
	listener := protocol.NewRequestID()
	owner := ref.Key() + "/" + listener
	desired := hosts.Mapping{Host: "payment.test", Address: "127.0.0.1"}
	interrupted := m.ForRequest(protocol.NewRequestID(), "up", ref, listener)
	interrupted.Run = func(_ context.Context, _ string, _ any, _ bool) *protocol.Error {
		return protocol.NewError("permission_required", "Interrupted fixture write.", 3, nil)
	}
	if e := interrupted.Sync(ctx, owner, []hosts.Mapping{desired}, ""); e == nil {
		t.Fatal("expected interrupted write")
	}
	before := m.RecoveryStatus()
	if before.Digest == "" || before.RouteRef == nil {
		t.Fatalf("expected valid pending operation: %+v", before)
	}

	call("profile", "rename", "arbiter", "services")
	if inventory := call("--format", "json", "proxy", "list", "--all-profiles"); !strings.Contains(inventory, `"profile":"services"`) {
		t.Fatal(inventory)
	}
	directory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if inventory := call("--format", "json", "proxy", "list", "--profile", "services", "--dir", directory); !strings.Contains(inventory, `"proxy":"payment"`) {
		t.Fatal(inventory)
	}
	for _, continuation := range []string{"", ` and start "serve:ops"`} {
		prompt := app.hostsRecoveryQuestion(m.RecoveryStatus(), continuation)
		if !strings.Contains(prompt, "A hosts change for services/payment is pending.") || strings.Contains(prompt, "arbiter") {
			t.Fatal(prompt)
		}
	}
	status := call("--format", "text", "proxy", "hosts", "status")
	if !strings.Contains(status, "services/"+ref.InstanceID+"/payment") || strings.Contains(status, "arbiter") {
		t.Fatal(status)
	}
	var response struct {
		Data struct{ Item hosts.RecoveryStatus }
	}
	if err := json.Unmarshal([]byte(call("--format", "json", "proxy", "hosts", "status")), &response); err != nil {
		t.Fatal(err)
	}
	item := response.Data.Item
	if item.RouteRef == nil || *item.RouteRef != ref || len(item.Changes) != 1 || item.Changes[0].Owner != owner {
		t.Fatalf("machine-visible recovery identity changed: %+v", item)
	}
	if after := m.RecoveryStatus(); after.Digest != before.Digest {
		t.Fatal("rename changed the confirmation digest")
	}
	m.Run = func(_ context.Context, _ string, input any, _ bool) *protocol.Error {
		body, e := m.System.Read()
		if e != nil {
			return e
		}
		rendered, e := hosts.Render(body, input.(hosts.Request).Mappings)
		if e != nil {
			return e
		}
		if err := os.WriteFile(path, rendered, 0640); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	if _, e := m.Recover(ctx, protocol.NewRequestID(), before.Digest); e != nil {
		t.Fatal(e)
	}
	if m.RecoveryStatus().State != "none" || !m.Prepared(owner, desired) {
		t.Fatal("recovery did not commit the saved owner and mapping")
	}
}
