package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/cliui"
)

func TestProfileLabelsInNestedNetworkAndDiagnosticOutput(t *testing.T) {
	instance := strings.Repeat("a", 32)
	route := map[string]any{"scope": "project", "profile": "arbiter", "instance_id": instance, "proxy": "payment"}
	data := map[string]any{"item": map[string]any{
		"digest": strings.Repeat("b", 64), "selection": map[string]any{"all": true},
		"routes": []any{route}, "hosts_owners": []any{"project/arbiter/" + instance + "/payment/listener"},
		"route_details": []any{map[string]any{
			"route_ref":    map[string]any{"scope": "project", "profile": "arbiter", "instance_id": instance, "proxy": "payment"},
			"profile_name": "services", "status": "ready", "effective_listener": "secure", "reason": "all",
		}},
	}}
	context := DisplayContext{ProfileName: func(name string) string {
		if name == "arbiter" {
			return "services"
		}
		return name
	}}
	encode := func(ok bool, key string, value any) []byte {
		t.Helper()
		b, err := json.Marshal(map[string]any{"schema_version": 1, "ok": ok, key: value})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	render := func(command string, public []byte) string {
		t.Helper()
		doc, err := BuildWithContext(command, public, nil, context)
		if err != nil {
			t.Fatal(err)
		}
		s, err := cliui.Render(doc, cliui.Options{Width: 120, CommandShells: []cliui.Shell{cliui.POSIX}})
		if err != nil {
			t.Fatal(err)
		}
		return string(s)
	}
	preview := render("proxy teardown", encode(true, "data", data))
	if !strings.Contains(preview, "Route services/"+instance+"/payment") ||
		!strings.Contains(preview, "project/services/"+instance+"/payment/listener") || strings.Contains(preview, "arbiter") ||
		// The explanation still joins its route after both names are projected.
		!strings.Contains(preview, "secure") || !strings.Contains(preview, "Ready") {
		t.Fatal(preview)
	}

	status := render("project status", encode(true, "data", map[string]any{
		"profile": "caller", "directory": "/work/caller", "complete": true, "items": []any{},
		"observations": []any{map[string]any{
			"command": "web", "service": "payment", "state": "unavailable",
			"allocation": map[string]any{"kind": "project", "profile": "arbiter", "directory": "/work/payment"},
		}},
	}))
	if !strings.Contains(status, "services") || strings.Contains(status, "arbiter") {
		t.Fatal(status)
	}

	public := encode(false, "error", map[string]any{
		"code": "owner_unavailable", "message": "Check the owner.",
		"details": map[string]any{
			"target": map[string]any{"kind": "command", "name": "payment", "profile": "arbiter"},
			"facts":  map[string]any{"owner_profile": "arbiter", "owner_directory": "/work/arbiter"},
			"remedies": []any{
				map[string]any{"state": "ready", "message": "Inspect the owner.", "required_inputs": []string{},
					"argv": []string{"devtools", "profile", "inspect", "arbiter"}, "effect": "read"},
				map[string]any{"state": "ready", "message": "Inspect the project routes.", "required_inputs": []string{},
					"argv": []string{"devtools", "--isolated-root", "/state/arbiter", "proxy", "list", "--profile", "arbiter", "--dir", "/work/arbiter"}, "effect": "read"},
				map[string]any{"state": "ready", "message": "Inspect the execution.", "required_inputs": []string{},
					"argv": []string{"devtools", "project", "status", "payment", "--profile=arbiter"}, "effect": "read"},
			},
		},
	})
	projected, err := decode(public)
	if err != nil {
		t.Fatal(err)
	}
	projectProfileLabels("project status", projected, context.ProfileName)
	details := projected.value.(map[string]any)["details"].(map[string]any)
	if details["target"].(map[string]any)["profile"] != "services" ||
		details["facts"].(map[string]any)["owner_profile"] != "services" ||
		details["facts"].(map[string]any)["owner_directory"] != "/work/arbiter" ||
		details["remedies"].([]any)[0].(map[string]any)["argv"].([]any)[3] != "services" {
		t.Fatal(details)
	}
	text := render("project status", public)
	if !strings.Contains(text, "--isolated-root /state/arbiter proxy list --profile services --dir /work/arbiter") ||
		!strings.Contains(text, "project status payment '--profile=services'") ||
		!strings.Contains(string(public), `"proxy","list","--profile","arbiter"`) {
		t.Fatal(text)
	}
}
