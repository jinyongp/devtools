package presentation

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/cliui"
)

func TestCommandInventoryDoesNotGrowASecondList(t *testing.T) {
	var items []any
	for i := 0; i < 27; i++ {
		items = append(items, map[string]any{"name": fmt.Sprintf("command-%02d", i), "exec": []string{"./scripts/project", "python", "-B", "-m", "unittest", "discover", "-s", "perf", "-p", "test_run.py"}, "env": "", "inject": false, "selection": "all", "serve": []string{}, "output": map[string]any{"mode": "auto"}})
	}
	doc := publicDocument(t, "command list", map[string]any{"profile": "fixture", "items": items})
	for _, width := range []int{40, 80, 120} {
		output, err := cliui.Render(doc, cliui.Options{Width: width})
		if err != nil {
			t.Fatal(err)
		}
		text := string(output)
		if lines := strings.Count(text, "\n"); lines > 32 {
			t.Fatalf("27 commands expanded to %d lines at width %d: %s", lines, width, text)
		}
		for i := 0; i < 27; i++ {
			if strings.Count(text, fmt.Sprintf("command-%02d", i)) != 1 {
				t.Fatal("command duplicated or missing", text)
			}
		}
		if strings.Count(text, "test_run.py") != 27 || strings.Contains(text, "argv tokens") || strings.Contains(text, "Details") || strings.ContainsAny(text, "·—•→") {
			t.Fatal("executable content replaced by counts or metadata", text)
		}
	}
}

func TestInventoryShowsNondefaultOperationalSettings(t *testing.T) {
	data := map[string]any{"profile": "fixture", "items": []any{map[string]any{
		"name": "web", "exec": []string{"node", "server.js"}, "env": "local", "inject": true,
		"selection": "web", "serve": []string{"http"}, "output": map[string]any{"mode": "raw"}, "values_update": "restart",
	}}}
	output, err := cliui.Render(publicDocument(t, "command list", data), cliui.Options{Width: 80})
	if err != nil {
		t.Fatal(err)
	}
	for _, need := range []string{"node server.js", "values: local", "bundle: web", "serves: http", "unmasked output", "restart on value changes"} {
		if !strings.Contains(string(output), need) {
			t.Fatalf("operational setting hidden: %q: %s", need, output)
		}
	}
}

func TestRecoveryNotesDoNotLoseRetryIdentity(t *testing.T) {
	data := map[string]any{"effects": "unknown", "retry": "same_request", "target": map[string]any{"request_id": "same-uuid"}}
	output, err := cliui.Render(cliui.NewDocument(recoveryNotes(data)...), cliui.Options{})
	if err != nil || !strings.Contains(string(output), "Changes may have been applied.") || !strings.Contains(string(output), "same request ID: same-uuid") || strings.Contains(string(output), "same_request") {
		t.Fatal(string(output), err)
	}
}

func TestReadinessExplainsFailureWithoutReportMetadata(t *testing.T) {
	data := map[string]any{"id": "process-id", "ready_configured": true, "readiness": map[string]any{
		"ready": false, "checked_at": "2026-10-26T00:00:00Z", "reason": "probe_failed", "exit_code": 7,
	}}
	output, err := cliui.Render(publicDocument(t, "process check", data), cliui.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"Not ready", "process-id", "The readiness check failed.", "exit code: 7"} {
		if !strings.Contains(string(output), expected) {
			t.Fatalf("lost %q: %s", expected, output)
		}
	}
	for _, noise := range []string{"Details", "checked_at", "ready_configured", "probe_failed"} {
		if strings.Contains(string(output), noise) {
			t.Fatalf("raw report metadata %q: %s", noise, output)
		}
	}
}

func TestAggregateDiagnosticKeepsSubsystemRecovery(t *testing.T) {
	data := map[string]any{"ready": false, "issues": []any{map[string]any{
		"section": "vault", "code": "vault_locked", "message": "Subsystem inspection could not complete.",
		"details": map[string]any{
			"effects": "unknown", "retry": "same_request", "target": map[string]any{"request_id": "recovery-uuid"},
			"causes":   []any{map[string]any{"message": "Unlock the vault before inspecting secrets."}},
			"remedies": []any{map[string]any{"message": "Inspect the vault.", "argv": []string{"devtools", "vault", "status"}, "required_inputs": []string{}, "effect": "read"}},
		},
	}}}
	output, err := cliui.Render(publicDocument(t, "diagnostics", data), cliui.Options{CommandShells: []cliui.Shell{cliui.POSIX}})
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"vault: Subsystem inspection", "Changes may have been applied.", "same request ID: recovery-uuid", "Unlock the vault", "Inspect the vault.", "\n  devtools vault status\n"} {
		if !strings.Contains(string(output), expected) {
			t.Fatalf("lost subsystem recovery %q: %s", expected, output)
		}
	}
	for _, noise := range []string{"Details", "vault_locked", "same_request", "effects"} {
		if strings.Contains(string(output), noise) {
			t.Fatalf("raw diagnostic metadata %q: %s", noise, output)
		}
	}
}

func TestDiagnosticActionsFollowTheIssuesAndKeepOneCopy(t *testing.T) {
	remedy := map[string]any{"argv": []string{"devtools", "vault", "status"}, "state": "ready", "message": "Inspect vault protection.", "required_inputs": []string{}, "effect": "read"}
	data := map[string]any{
		"ready": false, "vault": map[string]any{"status": "unknown"}, "platform": map[string]any{"os": "linux"},
		"issues": []any{map[string]any{
			"section": "vault", "message": "Protection could not be verified.", "details": map[string]any{"remedies": []any{remedy}},
		}},
		"next_actions": []any{remedy},
	}
	output, err := cliui.Render(publicDocument(t, "diagnostics", data), cliui.Options{CommandShells: []cliui.Shell{cliui.POSIX}})
	shown := string(output)
	issue, summary, next := strings.Index(shown, "Protection could not be verified."), strings.Index(shown, "Subsystem"), strings.Index(shown, "Next:")
	if err != nil || issue < 0 || summary <= issue || next <= summary || strings.Count(shown, "Next:") != 1 || strings.Count(shown, "  devtools vault status\n") != 1 {
		t.Fatal(shown, err)
	}
}

func TestConfigDiagnosticKeepsActionableSourceLocation(t *testing.T) {
	// Older causes without a message still identify the input to correct.
	const public = `{"schema_version":1,"ok":false,"error":{"code":"invalid_config","message":"Project configuration is invalid.","details":{"reason":"unknown_field","target":{"config_path":"/demo/devtools.toml"},"effects":"none","retry":"after_input_change","causes":[{"code":"invalid_config","reason":"unknown_field","sources":[{"kind":"config","path":["commands","test","typo"],"line":5,"column":3}]}]}}}`
	doc, err := Build("config check", []byte(public))
	if err != nil {
		t.Fatal(err)
	}
	output, err := cliui.Render(doc, cliui.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"Unknown configuration field.", "At /demo/devtools.toml:5:3 (commands.test.typo)."} {
		if !strings.Contains(string(output), expected) {
			t.Fatalf("lost actionable config diagnostic %q: %s", expected, output)
		}
	}
	if strings.Contains(string(output), "sources") || strings.Contains(string(output), "invalid_config") {
		t.Fatal("raw source tree in config error", string(output))
	}
	location := diagnosticLocations(map[string]any{"sources": []any{map[string]any{"kind": "argv", "offset": json.Number("2")}}})
	if len(location) != 0 {
		t.Fatal("routine parser offsets should stay in JSON")
	}
}
