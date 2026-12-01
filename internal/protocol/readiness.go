package protocol

import (
	"encoding/json"
	"time"
)

const ExecutableDependencyMissing = "executable_dependency_missing"

// ReadinessFailureCode reports a launch failure without exposing its inputs.
func ReadinessFailureCode(e *Error) string {
	if e.Code == "command_not_found" {
		if e.Details["reason"] == ExecutableDependencyMissing {
			return ExecutableDependencyMissing
		}
		return "executable_not_found"
	}
	if isReadinessFailureCode(e.Code) {
		return e.Code
	}
	return "execution_failed"
}

func isReadinessFailureCode(code string) bool {
	switch code {
	case "executable_not_found", ExecutableDependencyMissing, "invalid_argument", "unsupported_platform", "execution_failed":
		return true
	}
	return false
}

func projectReadinessFacts(facts, observation map[string]any) {
	reason, _ := observation["reason"].(string)
	switch reason {
	case "probe_passed", "probe_failed", "probe_timeout", "probe_execution_failed", "process_stopped":
	default:
		return
	}
	ready, ok := observation["ready"].(bool)
	checkedAt, _ := observation["checked_at"].(string)
	at, err := time.Parse(time.RFC3339Nano, checkedAt)
	if !ok || err != nil {
		return
	}
	result := map[string]any{"reason": reason, "ready": ready, "checked_at": at.UTC().Format(time.RFC3339Nano), "exit_code": nil}
	if v, ok := observation["exit_code"].(json.Number); ok {
		if _, err := v.Int64(); err == nil {
			result["exit_code"] = v
		}
	}
	if code, ok := observation["failure_code"].(string); reason == "probe_execution_failed" && ok && isReadinessFailureCode(code) {
		result["failure_code"] = code
	}
	facts["last_readiness"] = result
}
