package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/cliui"
)

func TestRemoteCheckTellsWhatToDoForEachHost(t *testing.T) {
	out := renderFixed(t, "remote check", map[string]any{"items": []any{
		map[string]any{"name": "builder", "host_env": "BUILDER_HOST", "state": "ready", "os": "linux", "arch": "arm64", "git": "2.43.0", "connect_ms": 72, "survives_disconnect": true, "omitted_variables": []any{}},
		map[string]any{"name": "old", "host_env": "OLD_HOST", "state": "ready", "os": "darwin", "arch": "amd64", "git_problem": "Git is not installed", "connect_ms": 5, "survives_disconnect": false, "omitted_variables": []any{"JAVA_HOME", "SDK"}},
		map[string]any{"name": "spare", "host_env": "SPARE_HOST", "state": "not_set"},
	}})
	words := strings.Join(strings.Fields(out), " ")
	for _, want := range []string{
		"builder Ready linux/arm64 2.43.0 72 ms", "old Ready darwin/amd64 no 5 ms", "spare Not set up",
		"Git is not installed on old. Files are sent, but no commits, tags or staged changes.",
		"old ends commands when the connection breaks, because systemd there uses KillUserProcesses=yes.",
		"Not sent to old, because their paths do not exist there: JAVA_HOME, SDK.",
		"Set SPARE_HOST to a host, user@host or an alias of ~/.ssh/config to use spare.",
	} {
		if !strings.Contains(words, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(words, "Not sent to builder") {
		t.Error(out)
	}
}

func TestRemoteStopTellsWhetherItStillRan(t *testing.T) {
	item := map[string]any{"id": "0123", "command": "test", "host": "builder"}
	for changed, want := range map[bool]string{true: "Stopped test on builder. Its result was dropped.", false: "test no longer ran on builder. Its result was dropped."} {
		if out := renderFixed(t, "remote stop", map[string]any{"item": item, "changed": changed}); !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

func TestRemoteErrorsShowWhatStayedHereAndTheChoices(t *testing.T) {
	failure := func(code string, facts map[string]any, remedies ...any) string {
		t.Helper()
		encoded, err := json.Marshal(map[string]any{"schema_version": 1, "ok": false, "error": map[string]any{
			"code": code, "message": "test finished on builder.", "details": map[string]any{
				"operation": "command run", "phase": "observe", "target": map[string]any{"kind": "command", "name": "test"}, "sources": []any{}, "reason": "fixture",
				"facts": facts, "checks": []any{}, "causes": []any{}, "primary_cause_id": nil, "remedies": append([]any{}, remedies...), "retry": "inspect_first", "effects": "partial",
			}}})
		if err != nil {
			t.Fatal(err)
		}
		document, err := Build("command run", encoded)
		if err != nil {
			t.Fatal(err)
		}
		out, err := cliui.Render(document, cliui.Options{Width: 120, CommandShells: []cliui.Shell{cliui.POSIX}})
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	out := failure("remote_changes_kept", map[string]any{"remote_host": "builder", "remote_kept": []any{
		map[string]any{"kind": "file", "name": "README.md", "saved": "/kept/README.md"},
		map[string]any{"kind": "deleted_file", "name": "old.txt"},
		map[string]any{"kind": "reference", "name": "refs/heads/main", "saved": "refs/devtools/builder/heads/main"},
	}}, map[string]any{"state": "manual", "effect": "read", "argv": []any{"git", "log", "main...refs/devtools/builder/heads/main"}, "required_inputs": []any{}, "message": "Compare the branch with yours."})
	words := strings.Join(strings.Fields(out), " ")
	for _, want := range []string{"Error: test finished on builder.", "Kept here From builder", "README.md /kept/README.md", "old.txt deleted on builder", "branch main refs/devtools/builder/heads/main", "git log main...refs/devtools/builder/heads/main"} {
		if !strings.Contains(words, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	for _, noise := range []string{"'test':", "Some changes", "Host "} {
		if strings.Contains(out, noise) {
			t.Errorf("unexpected %q:\n%s", noise, out)
		}
	}
	out = failure("invalid_argument", map[string]any{"field": "id", "remote_runs": []any{map[string]any{"id": "0123", "command": "test", "host": "builder", "started_at": "2026-12-13T08:00:00Z"}}})
	if words := strings.Join(strings.Fields(out), " "); !strings.Contains(words, "ID Command Host Started 0123 test builder 2026-12-13 17:00:00+09:00") {
		t.Error(out)
	}
}
