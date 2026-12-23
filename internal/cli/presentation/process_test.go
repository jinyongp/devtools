package presentation

import (
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/cliui"
)

func TestProcessStatusSummarizesControlReadinessAndChangedInputs(t *testing.T) {
	const id = "e3193d8f-aa94-498e-ad52-deecbd7bbc1f"
	input := map[string]any{"identity": map[string]any{"effective_input_revision": "INTERNAL-REVISION"}, "slots": []any{}}
	data := map[string]any{
		"item": map[string]any{"id": id, "command": "dev:docs", "mode": "managed", "state": "running", "profile": "app", "directory": "/work/ui",
			"ready_configured": true, "readiness": map[string]any{"ready": false, "reason": "probe_timeout"},
			"control": map[string]any{"state": "available", "stop": true, "restart": false, "check": true},
			"cleanup": map[string]any{"state": "not_requested", "scope": "process_group"}},
		"values": map[string]any{"state": "pending", "current": input, "delivered": input},
	}
	for _, width := range []int{40, 120} {
		out, err := cliui.Render(publicDocument(t, "process status", data), cliui.Options{Width: width})
		s := strings.Join(strings.Fields(string(out)), " ")
		last := -1
		for _, want := range []string{"dev:docs: Running.", "Control Available (stop, check readiness)", "Last readiness Not ready", "readiness check timed out", "Value inputs changed since launch", id, "/work/ui"} {
			at := strings.Index(s, want)
			if err != nil || at <= last {
				t.Fatalf("width %d: %q missing or out of order: %s (%v)", width, want, s, err)
			}
			last = at
		}
		for _, noise := range []string{"INTERNAL-REVISION", "not_requested", "false", "restart", "[]"} {
			if strings.Contains(s, noise) {
				t.Fatalf("width %d: unexpected %q: %s", width, noise, s)
			}
		}
	}
}

func TestComposeServicesShowStateAndAddresses(t *testing.T) {
	proxies := []any{map[string]any{"name": "web", "service": "web", "url": "https://web.p1.app.localhost:4000"}}
	status := renderFixed(t, "project status", map[string]any{
		"profile": "app", "directory": "/workspace", "complete": true, "items": []any{}, "observations": []any{}, "diagnostics": []any{}, "next_actions": []any{},
		"docker": map[string]any{
			"services": []any{map[string]any{"command": "site", "service": "web", "state": "running", "health": "healthy"}},
			"ingress":  map[string]any{"dashboard": "https://devtools.p1.app.localhost:4000", "proxies": proxies},
		},
	})
	for _, want := range []string{"Compose services", "site", "healthy", "https://web.p1.app.localhost:4000", "https://devtools.p1.app.localhost:4000"} {
		if !strings.Contains(status, want) {
			t.Fatalf("missing %q: %s", want, status)
		}
	}
	if strings.Contains(status, "No active executions") {
		t.Fatal(status)
	}
	up := renderFixed(t, "project up", map[string]any{
		"action": "up", "profile": "app", "directory": "/workspace", "changed": true, "items": []any{map[string]any{"command": "site", "status": "ready"}}, "addresses": proxies,
		"next_actions": []any{map[string]any{"message": "site: needs a step", "state": "ready", "argv": []any{"docker", "compose", "ps"}, "required_inputs": []any{}}},
	})
	for _, want := range []string{"https://web.p1.app.localhost:4000", "site: needs a step", "docker compose ps"} {
		if !strings.Contains(up, want) {
			t.Fatalf("missing %q: %s", want, up)
		}
	}
}

func TestSavedProcessRequestShowsRecordedResultWithoutAdvertisingLiveControl(t *testing.T) {
	data := map[string]any{"item": map[string]any{"request_id": "request-id", "state": "completed", "result": map[string]any{
		"item": map[string]any{"id": "execution-id", "command": "dev:web", "state": "running", "control": map[string]any{"stop": true}, "input_version": "INTERNAL-INPUT"},
	}}}
	s := renderFixed(t, "process request show", data)
	for _, want := range []string{"Saved process request: Completed.", "request-id", "Recorded execution", "Running", "execution-id", "dev:web"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q: %s", want, s)
		}
	}
	if strings.Contains(s, "INTERNAL-INPUT") || strings.Contains(s, "stop") {
		t.Fatal(s)
	}
}

func TestValueInspectionShowsKeyScopeWithoutInternalSlotIdentities(t *testing.T) {
	data := map[string]any{"profile": "app", "env": "local", "selection": "web", "values": map[string]any{
		"state": "unknown", "reason": "inspection_only", "current": map[string]any{"integrity_verified": false, "slots": []any{
			map[string]any{"name": "PORT", "kind": "variable", "slot_id": "INTERNAL-PORT"},
			map[string]any{"name": "KEY", "kind": "secret", "env": "local", "slot_id": "INTERNAL-KEY"},
		}},
	}}
	s := renderFixed(t, "values inspect", data)
	for _, want := range []string{"Value inputs", "Bundle", "PORT", "variable", "Common", "KEY", "secret", "local", "Storage integrity was not checked."} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q: %s", want, s)
		}
	}
	if strings.Contains(s, "INTERNAL-") || strings.Contains(s, "inspection_only") {
		t.Fatal(s)
	}
}
