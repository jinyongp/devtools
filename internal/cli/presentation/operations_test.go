package presentation

import (
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/cliui"
)

func TestUpdateReportsOutcomeAndShortcutWarningsWithoutDetails(t *testing.T) {
	for _, tc := range []struct {
		changed bool
		status  string
		want    string
	}{
		{true, "unchanged", "Updated devtools to 0.35.0."},
		{false, "unchanged", "Devtools 0.35.0 is already installed."},
		{true, "created", "Shortcut 'dvt' is available."},
		{true, "skipped_conflict", "another command already uses that name"},
		{true, "failed", "could not be updated. Use devtools instead."},
	} {
		data := map[string]any{"action": "update", "version": "0.35.0", "changed": tc.changed, "alias": map[string]any{"name": "dvt", "status": tc.status}}
		out, err := cliui.Render(publicDocument(t, "update", data), cliui.Options{})
		if err != nil || !strings.Contains(string(out), tc.want) || strings.Contains(string(out), "Details") || strings.Contains(string(out), "unchanged") && tc.status == "unchanged" {
			t.Fatal(string(out), err)
		}
	}
	// Unrequested extension fields remain in JSON and do not expand text.
	data := map[string]any{"action": "update", "version": "0.35.0", "changed": true, "alias": map[string]any{"name": "dvt", "status": "unchanged"}, "new_field": "preserved"}
	out, _ := cliui.Render(publicDocument(t, "update", data), cliui.Options{})
	if strings.Contains(string(out), "preserved") || strings.Contains(string(out), "Details") {
		t.Fatal(string(out))
	}
	data["storage"] = map[string]any{"status": "ready", "proxy": map[string]any{"exposures": []any{
		map[string]any{"state": "restored", "previous_url": "https://old.example", "item": map[string]any{"url": "https://replacement.example"}},
	}}}
	out, _ = cliui.Render(publicDocument(t, "update", data), cliui.Options{})
	if !strings.Contains(string(out), "https://replacement.example") {
		t.Fatal("updated share URL missing", string(out))
	}
}

// The step that can follow an update is shown, once, as the next action.
func TestUpdateShowsTheKeychainReapprovalAsNextAction(t *testing.T) {
	remedy := map[string]any{"argv": []string{"devtools", "vault", "unlock", "--interactive"}, "state": "ready", "message": "The Keychain may ask you to approve this updated version.", "required_inputs": []string{}, "effect": "value_write"}
	data := map[string]any{"action": "update", "version": "0.56.0", "changed": true, "binary_changed": true, "alias": map[string]any{"name": "dvt", "status": "unchanged"}, "next_actions": []any{remedy}}
	out, err := cliui.Render(publicDocument(t, "update", data), cliui.Options{CommandShells: []cliui.Shell{cliui.POSIX}})
	shown := string(out)
	if err != nil || strings.Count(shown, "devtools vault unlock --interactive") != 1 || !strings.Contains(shown, "Next:") {
		t.Fatal(shown, err)
	}
}

func TestOperationStatesDoNotClaimNewEffects(t *testing.T) {
	for _, tc := range []struct {
		command string
		data    map[string]any
		prefix  string
	}{
		{"variable set", map[string]any{"changed": true, "profile": "demo", "revision": "revision-full", "request_id": "uuid-full"}, "Updated variable."},
		{"variable set", map[string]any{"changed": false, "profile": "demo"}, "No changes to variable."},
		{"variable set", map[string]any{"changed": true, "dry_run": true, "profile": "demo"}, "Preview: Set variable."},
		{"variable set", map[string]any{"changed": true, "replayed": true, "profile": "demo"}, "Recorded result: Updated variable."},
		{"cleanup preview", map[string]any{"items": []any{}, "digest": "digest-full"}, "Preview:"},
		{"doctor", map[string]any{"ready": false, "state": "unknown", "checks": []any{}, "commands": []any{}}, "Doctor: Unverified."},
		{"doctor", map[string]any{"ready": false, "state": "not_ready", "checks": []any{}, "commands": []any{}}, "Doctor: Not ready."},
		{"doctor", map[string]any{"ready": false, "state": "future_state", "checks": []any{}, "commands": []any{}}, "Doctor: Unrecognized: future_state."},
	} {
		out, err := cliui.Render(publicDocument(t, tc.command, tc.data), cliui.Options{})
		if err != nil || !strings.HasPrefix(string(out), tc.prefix) {
			t.Fatal(tc.command, string(out), err)
		}
		if strings.HasPrefix(tc.prefix, "Preview:") || strings.HasPrefix(tc.prefix, "Recorded result:") {
			if strings.HasPrefix(strings.Split(string(out), "\n")[0], "Updated") {
				t.Fatal("saved/planned change described as newly applied", string(out))
			}
		}
	}
	out, _ := cliui.Render(publicDocument(t, "variable set", map[string]any{"changed": "new-type", "effects": "unknown"}), cliui.Options{})
	if !strings.HasPrefix(string(out), "Cannot summarize this result with the current text contract.\n") || !strings.Contains(string(out), "new-type") {
		t.Fatal("invalid optional state was interpreted as success", string(out))
	}
}

func TestDiagnosticMessagesAndActionsDoNotDumpMetadata(t *testing.T) {
	data := map[string]any{"state": "not_ready", "ready": false, "checks": []any{
		map[string]any{"id": "tool", "status": "fail", "required": true, "message": "Original check message.", "target": map[string]any{"name": "node"}, "future_check": "keep-check", "remedies": []any{map[string]any{"message": "Original remedy message.", "argv": []string{"devtools", "help", "doctor"}, "required_inputs": []string{}, "effect": "read"}}},
		map[string]any{"id": "future", "status": "unrecognized", "message": "Do not infer READY from this message."},
	}, "commands": []any{}, "warnings": []any{map[string]any{"code": "warning_code", "key": "PORT", "message": "Original warning message.", "future_warning": "keep-warning"}}, "effects": "unknown", "retry": "inspect_first"}
	out, err := cliui.Render(publicDocument(t, "doctor", data), cliui.Options{CommandShells: []cliui.Shell{cliui.POSIX, cliui.Fish}})
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"Doctor: Not ready.", "Original check message.", "Original remedy message.", "Original warning message.", "node", "Changes may have been applied.", "devtools help doctor"} {
		if !strings.Contains(string(out), expected) {
			t.Errorf("lost %q: %s", expected, out)
		}
	}
	for _, noise := range []string{"keep-check", "keep-warning", "inspect_first", "Details", "effect"} {
		if strings.Contains(string(out), noise) {
			t.Errorf("metadata leaked into a diagnostic: %q: %s", noise, out)
		}
	}
}

func TestTaskLifecycleCompletionExecutionAndDocuments(t *testing.T) {
	data := map[string]any{"profile": "demo", "revision": 42, "valid": true, "execution_ready": false, "closable": false,
		"item":      map[string]any{"id": "id-full", "title": "Fixture task", "state": "done", "completion_status": "stale", "execution_status": "idle", "description": "first line\nsecond line", "future": 0},
		"blockers":  []any{map[string]any{"message": "Original blocker.", "target_id": "dependency-full"}},
		"documents": map[string]any{"plan": map[string]any{"body": "# Plan\nOriginal document body.", "task_ids": []string{"id-full"}, "future_document": false}, "한글": map[string]any{"body": "문서"}},
		"nodes":     []any{map[string]any{"id": "id-full", "state": "done", "completion_status": "stale", "execution_status": "idle"}},
		"edges":     []any{map[string]any{"from": "id-full", "to": "dependency-full"}}, "next_cursor": "cursor-full",
	}
	out, err := cliui.Render(publicDocument(t, "task workstream context", data), cliui.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"id-full", "Done", "Completion", "Stale", "Execution", "Idle", "Original blocker.", "dependency-full", "first line\n", "second line", "# Plan\n", "Original document body.", "cursor-full"} {
		if !strings.Contains(string(out), expected) {
			t.Errorf("lost %q: %s", expected, out)
		}
	}
	if strings.HasPrefix(string(out), "OK") {
		t.Fatal("valid was confused with executable/closable", string(out))
	}
}

func TestErrorPresentationKeepsConsequencesAndRecovery(t *testing.T) {
	const public = `{"schema_version":1,"ok":false,"error":{"code":"partial_failure","message":"Original failure message.","new_error_field":"keep-top","details":{"target":{"name":"demo"},"checks":[{"id":"one","status":"fail","message":"Check original."}],"causes":[{"code":"nested","reason":"unknown","new_cause":"keep-cause"}],"effects":"partial","retry":"inspect_first","request_id":"uuid-original","new_diagnostic":"keep-details","remedies":[{"message":"Original next action.","argv":["devtools","help","project"],"required_inputs":[],"effect":"read"}]}}}`
	doc, err := Build("project up", []byte(public))
	if err != nil {
		t.Fatal(err)
	}
	out, err := cliui.Render(doc, cliui.Options{CommandShells: []cliui.Shell{cliui.POSIX, cliui.Fish}})
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"Error: Original failure message.", "nested", "Some changes were applied.", "Check the current state", "uuid-original", "Original next action.", "devtools help project"} {
		if !strings.Contains(string(out), expected) {
			t.Errorf("lost %q: %s", expected, out)
		}
	}
	if strings.Index(string(out), "Some changes were applied.") > strings.Index(string(out), "Original next action.") {
		t.Fatal("recovery action appeared before effect/retry context", string(out))
	}
	for _, noise := range []string{"partial_failure", "inspect_first", "keep-details", "keep-top", "keep-cause", "Details", "target"} {
		if strings.Contains(string(out), noise) {
			t.Errorf("debug field %q obscures recovery: %s", noise, out)
		}
	}
}
