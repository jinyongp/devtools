package protocol

import (
	"bytes"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/configcontract"
)

func TestPublicReadinessTimeoutKeepsOnlyTheSafeObservation(t *testing.T) {
	observation := map[string]any{
		"ready": false, "reason": "probe_execution_failed", "checked_at": "2026-12-01T00:00:00Z",
		"failure_code": "executable_not_found", "exit_code": nil, "stdout": "private",
	}
	error := NewError("readiness_timeout", "Timed out.", 3, map[string]any{"facts": map[string]any{"last_readiness": observation}})
	projected := Public(error, "process wait").Details["facts"].(map[string]any)["last_readiness"].(map[string]any)
	if len(projected) != 5 || projected["reason"] != observation["reason"] || projected["failure_code"] != observation["failure_code"] {
		t.Fatal(projected)
	}
	observation["failure_code"] = "private"
	projected = Public(error, "process wait").Details["facts"].(map[string]any)["last_readiness"].(map[string]any)
	if len(projected) != 4 {
		t.Fatal(projected)
	}
}

func TestPublicDiagnosticsPreserveCausesAndPartialOutcomes(t *testing.T) {
	e := NewError("service_partial_failure", "Some commands could not be started.", 3, map[string]any{
		"path": "PRIVATE-STORAGE", "body": "PRIVATE-BODY",
		"items": []any{
			map[string]any{"command": "web", "changed": true, "status": "started", "item": map[string]any{"id": "sample-process", "token": "PRIVATE-TOKEN"}},
			map[string]any{"command": "api", "status": "failed", "condition": map[string]any{"code": "requirements_failed", "details": map[string]any{"reason": "prerequisites", "causes": []any{map[string]any{"code": "env_not_found", "reason": "not_declared", "path": "PRIVATE-STORAGE"}}}}},
		},
	})
	projected := Public(e, "services up")
	if projected.Details["effects"] != "partial" || len(projected.Details["causes"].([]any)) != 2 {
		t.Fatal(projected.Details)
	}
	var output bytes.Buffer
	if err := Failure(&output, projected); err != nil {
		t.Fatal(err)
	}
	b := output.Bytes()
	if strings.Contains(string(b), "PRIVATE-") {
		t.Fatal("private metadata escaped projection", string(b))
	}
	value, issue := configcontract.Decode(b)
	if issue != nil {
		t.Fatal(issue)
	}
	if issues := configcontract.Validate("Failure", value); len(issues) != 0 {
		t.Fatal(issues, string(b))
	}
	if !strings.Contains(string(b), `"id":"sample-process"`) {
		t.Fatal("partial success identifier lost")
	}
}
