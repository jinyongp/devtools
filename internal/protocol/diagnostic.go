package protocol

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/jinyongp/devtools/internal/lazyregexp"
)

// Public projects domain details onto the public diagnostic allowlist. Private paths,
// request bodies and execution/session credentials never cross this boundary.
func Public(e *Error, operation string) *Error {
	copy := *e
	old := e.Details
	if old == nil {
		old = map[string]any{}
	}
	if operation == "" {
		operation = "devtools"
	}
	phase := "validate"
	if value, ok := old["phase"].(string); ok {
		phase = value
	}
	reason := e.Code
	if value, ok := old["reason"].(string); ok && value != "" {
		reason = value
	}
	if e.Code == "command_not_found" && e.ExitCode == 127 {
		copy.Code = "executable_not_found"
		if reason != ExecutableDependencyMissing {
			reason = "not_found"
		}
	}
	target := map[string]any{"kind": "command", "name": operation}
	if value := diagnosticObject(old["target"]); value != nil {
		for _, key := range []string{"kind", "name", "command", "profile", "env", "directory", "config_path", "id", "request_id", "revision", "bundle", "mode"} {
			if v, ok := value[key].(string); ok {
				target[key] = v
			}
		}
		if _, named := value["name"]; !named {
			if id, ok := value["id"].(string); ok {
				target["name"] = id
			}
		}
	}
	if _, ok := target["name"]; !ok {
		target["name"] = operation
	}
	for _, key := range []string{"profile", "env", "command", "bundle", "request_id", "id"} {
		if v, ok := old[key].(string); ok {
			target[key] = v
		}
	}
	if e.Code == "invalid_config" {
		if path, ok := old["path"].(string); ok {
			target["config_path"] = path
		}
	}
	facts := map[string]any{}
	allowed := []string{"condition_kind", "expected_kind", "actual_kind", "expected_type", "observed_type", "limit_kind", "observed", "limit", "import_items", "expected_version", "observed_version", "state", "expected_revision", "observed_revision", "candidate_digest", "backup_name", "os_code", "input_role", "resource", "field", "rule", "allowed", "minimum", "maximum", "actual_length", "suggestions", "reason", "executable", "search_origin", "domain", "stage", "context_reason", "expected_target_kind", "actual_target_kind", "affected_count", "outcomes"}
	if value, ok := old["facts"].(map[string]any); ok {
		for _, key := range allowed {
			if v, ok := value[key]; ok {
				facts[key] = v
			}
		}
		projectCorrectionFacts(facts, value)
		projectHostsFacts(facts, diagnosticObject(value["hosts"]))
		if e.Code == "readiness_timeout" {
			projectReadinessFacts(facts, diagnosticObject(value["last_readiness"]))
		}
	}
	// Process failures expose outcome metadata, never the complete private record.
	if value, ok := old["facts"].(map[string]any); ok {
		for _, key := range []string{"outage", "changed", "replayed"} {
			if v, ok := value[key].(bool); ok {
				facts[key] = v
			}
		}
		if v, ok := value["previous_id"].(string); ok && ValidUUID(v) {
			facts["previous_id"] = v
		}
	}
	projectCorrectionFacts(facts, old)
	projectResourceFacts(facts, diagnosticObject(old["facts"]))
	projectValueSyncFacts(facts, diagnosticObject(old["facts"]))
	projectRemoteFacts(facts, diagnosticObject(old["facts"]))
	if values, ok := facts["outcomes"]; ok {
		out := []any{}
		for _, value := range diagnosticArray(values) {
			item := diagnosticObject(value)
			safe := map[string]any{}
			for _, key := range []string{"kind", "name", "id", "state", "code"} {
				if v, ok := item[key].(string); ok {
					safe[key] = v
				}
			}
			if v, ok := item["changed"].(bool); ok {
				safe["changed"] = v
			}
			out = append(out, safe)
		}
		facts["outcomes"] = out
	}
	importItems := facts["import_items"]
	if e.Code == "import_conflict" {
		importItems = old["items"]
	}
	if importItems != nil {
		out := []any{}
		for _, item := range diagnosticArray(importItems) {
			v := diagnosticObject(item)
			key, kok := v["key"].(string)
			kind, _ := v["kind"].(string)
			action, _ := v["action"].(string)
			if kok && (kind == "variable" || kind == "secret") && (action == "conflict" || action == "kind_conflict") {
				out = append(out, map[string]any{"key": key, "kind": kind, "action": action})
			}
		}
		facts["import_items"] = out
	}
	for _, key := range []string{"domain", "resource", "field", "stage", "state", "input_role", "expected_revision", "observed_revision"} {
		if v, ok := old[key].(string); ok {
			facts[key] = v
		}
	}
	if v, ok := old["os_error"]; ok {
		facts["os_code"] = v
	}
	if stage, ok := old["operation"].(string); ok && stage != operation {
		if _, exists := facts["stage"]; !exists {
			facts["stage"] = stage
		}
	}
	for _, key := range []string{"context_reason", "expected_target_kind", "actual_target_kind", "affected_count"} {
		if value, ok := old[key]; ok {
			facts[key] = value
		}
	}
	if value, ok := old["current_revision"]; ok {
		facts["observed_revision"] = value
	}
	outcomes := []any{}
	for _, item := range diagnosticArray(old["items"]) {
		value := diagnosticObject(item)
		name, ok := value["command"].(string)
		if !ok {
			continue
		}
		state, _ := value["status"].(string)
		changed, _ := value["changed"].(bool)
		outcome := map[string]any{"kind": "command", "name": name, "state": state, "changed": changed}
		if record := diagnosticObject(value["item"]); record != nil {
			if id, ok := record["id"].(string); ok {
				outcome["id"] = id
			}
		}
		if condition := diagnosticObject(value["condition"]); condition != nil {
			if code, ok := condition["code"].(string); ok {
				outcome["code"] = code
			}
		}
		outcomes = append(outcomes, outcome)
	}
	if len(outcomes) > 0 {
		facts["outcomes"] = outcomes
	}
	sources := diagnosticArray(old["sources"])
	if sources == nil {
		sources = []any{}
	}
	checks := old["checks"]
	if checks == nil {
		checks = []any{}
	}
	allChecks := diagnosticArray(checks)
	topChecks := append([]any(nil), allChecks...)
	causes := old["causes"]
	if causes == nil {
		causes = []any{}
	}
	projectedCauses := []any{}
	topCauses := map[string]map[string]any{}
	topParents := map[string][]any{}
	groupNumber := 0
	childRemedies := []any{}
	if list := diagnosticArray(causes); list != nil {
		for _, item := range list {
			value := diagnosticObject(item)
			if value["code"] == nil {
				continue
			}
			group := publicCause(value, operation)
			originalID, _ := value["id"].(string)
			if originalID != "" {
				topCauses[originalID] = diagnosticObject(group[0])
				if parents := diagnosticArray(value["caused_by"]); parents != nil {
					topParents[originalID] = append([]any{}, parents...)
				}
			}
			if len(group) > 1 {
				groupNumber++
				// The wrapper and its child graph use separate ID namespaces.
				diagnosticObject(group[0])["id"] = "wrapper"
				namespaceCauseGraph(group, nil, fmt.Sprintf("g%d:", groupNumber))
			}
			projectedCauses = append(projectedCauses, group...)
		}
	}
	for _, item := range diagnosticArray(old["items"]) {
		value := diagnosticObject(item)
		if condition := diagnosticObject(value["condition"]); condition != nil {
			condition["target"] = map[string]any{"kind": "command", "name": value["command"]}
			group := publicCause(condition, operation)
			var childChecks []any
			if details := diagnosticObject(condition["details"]); details != nil {
				childChecks = diagnosticArray(details["checks"])
				childRemedies = append(childRemedies, diagnosticArray(details["remedies"])...)
			}
			groupNumber++
			if len(group) > 1 {
				diagnosticObject(group[0])["id"] = "wrapper"
			}
			namespaceCauseGraph(group, childChecks, fmt.Sprintf("g%d:", groupNumber))
			projectedCauses = append(projectedCauses, group...)
			allChecks = append(allChecks, childChecks...)
		}
	}
	outerIDs := map[string]string{}
	for id, cause := range topCauses {
		outerIDs[id], _ = cause["id"].(string)
	}
	remapCauseReferences(topChecks, "blocked_by", outerIDs)
	for id, parents := range topParents {
		topCauses[id]["caused_by"] = parents
		remapCauseReferences([]any{topCauses[id]}, "caused_by", outerIDs)
	}
	causes = projectedCauses
	if allChecks == nil {
		allChecks = []any{}
	}
	for i, item := range allChecks {
		check := diagnosticObject(item)
		if check != nil {
			if check["blocked_by"] == nil {
				check["blocked_by"] = []any{}
			}
			allChecks[i] = check
		}
	}
	checks = allChecks
	remedies := old["remedies"]
	if remedies == nil && len(childRemedies) > 0 {
		remedies = childRemedies
	}
	if remedies == nil {
		argv := []string{"devtools", "help"}
		if operation != "devtools" {
			argv = append(argv, strings.Fields(operation)...)
		}
		remedies = []Remedy{{State: "ready", Argv: argv, RequiredInputs: []string{}, Message: "Inspect the accepted inputs and next actions for this operation.", Effect: "read"}}
	}
	retry := "after_input_change"
	if copy.ExitCode == 1 {
		retry = "after_dependency_change"
	}
	if value, ok := old["retry"].(string); ok {
		retry = value
	}
	effects := "none"
	if changed, ok := old["changed"].(bool); ok && changed {
		effects = "committed"
	}
	for _, item := range diagnosticArray(old["items"]) {
		if changed, ok := diagnosticObject(item)["changed"].(bool); ok && changed {
			effects = "partial"
		}
	}
	if value, ok := old["effects"].(string); ok {
		effects = value
	}
	used := map[string]bool{}
	for _, item := range projectedCauses {
		if id, ok := diagnosticObject(item)["id"].(string); ok && causeID.MatchString(id) {
			used[id] = true
		}
	}
	renames := map[string]string{}
	for i, item := range projectedCauses {
		cause := diagnosticObject(item)
		if oldID, _ := cause["id"].(string); !causeID.MatchString(oldID) {
			for n := 1; ; n++ {
				id := fmt.Sprintf("c%d", n)
				if !used[id] {
					cause["id"], used[id] = id, true
					if oldID != "" {
						renames[oldID] = id
					}
					break
				}
			}
		}
		projectedCauses[i] = cause
	}
	remapCauseReferences(projectedCauses, "caused_by", renames)
	remapCauseReferences(allChecks, "blocked_by", renames)
	var primary any
	if id, ok := old["primary_cause_id"].(string); ok {
		if cause := topCauses[id]; cause != nil {
			id, _ = cause["id"].(string)
		}
		for _, item := range projectedCauses {
			cause := diagnosticObject(item)
			if cause["id"] == id && len(diagnosticArray(cause["caused_by"])) == 0 {
				primary = id
			}
		}
	}
	copy.Details = map[string]any{"operation": operation, "phase": phase, "target": target, "sources": sources, "reason": reason, "facts": facts, "checks": checks, "causes": causes, "primary_cause_id": primary, "remedies": remedies, "retry": retry, "effects": effects}
	if report, ok := old["report"]; ok {
		copy.Details["report"] = report
	}
	return &copy
}

func projectHostsFacts(facts, input map[string]any) {
	if input == nil {
		return
	}
	out := map[string]any{}
	for _, key := range []string{"origin_request_id", "step_id", "listener_id"} {
		if id, ok := input[key].(string); ok && ValidUUID(id) {
			out[key] = id
		}
	}
	for key, allowed := range map[string][]string{
		"file_state":    {"none", "before", "after", "diverged", "unavailable"},
		"cleanup_state": {"pending", "committed", "unknown"},
	} {
		for _, value := range allowed {
			if input[key] == value {
				out[key] = value
			}
		}
	}
	ref := diagnosticObject(input["route_ref"])
	name := regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	instance := regexp.MustCompile(`^[a-f0-9]{32}$`)
	stringField := func(key string) string {
		value, _ := ref[key].(string)
		return value
	}
	switch ref["scope"] {
	case "global":
		if id := stringField("route_id"); ValidUUID(id) {
			out["route_ref"] = map[string]any{"scope": "global", "route_id": id}
		}
	case "project":
		profile, id, proxy := stringField("profile"), stringField("instance_id"), stringField("proxy")
		if name.MatchString(profile) && instance.MatchString(id) && name.MatchString(proxy) {
			out["route_ref"] = map[string]any{"scope": "project", "profile": profile, "instance_id": id, "proxy": proxy}
		}
	}
	if len(out) > 0 {
		facts["hosts"] = out
	}
}

var diagnosticName = lazyregexp.New(`^[a-z][a-z0-9_.-]{0,127}$`)
var diagnosticOption = lazyregexp.New(`^[a-z][a-z0-9-]{0,63}$`)
var causeID = regexp.MustCompile(`^c[1-9][0-9]*$`)

// These fields are produced by validators, never by copying a request body.
// Keep false and zero while rejecting differently typed or unbounded metadata.
func projectCorrectionFacts(out, input map[string]any) {
	if v, ok := input["observed_exact"].(bool); ok {
		out["observed_exact"] = v
	}
	switch v := input["operation_index"].(type) {
	case int:
		if v >= 0 {
			out["operation_index"] = v
		}
	case int64:
		if v >= 0 {
			out["operation_index"] = v
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && n >= 0 {
			out["operation_index"] = v
		}
	}
	for _, key := range []string{"edit_operation", "rule_id"} {
		if v, ok := input[key].(string); ok && diagnosticName.MatchString(v) {
			out[key] = v
		}
	}
	if v, ok := input["reference_id"].(string); ok && ValidUUID(v) {
		out["reference_id"] = v
	}
	if values := diagnosticArray(input["options"]); len(values) > 0 && len(values) <= 64 {
		names := []string{}
		for _, value := range values {
			name, ok := value.(string)
			if !ok || !diagnosticOption.MatchString(name) {
				return
			}
			names = append(names, name)
		}
		out["options"] = names
	}
}

func diagnosticObject(value any) map[string]any {
	if value == nil {
		return nil
	}
	if m, ok := value.(map[string]any); ok {
		return m
	}
	data, e := json.Marshal(value)
	if e != nil {
		return nil
	}
	var m map[string]any
	d := json.NewDecoder(strings.NewReader(string(data)))
	d.UseNumber()
	if d.Decode(&m) != nil {
		return nil
	}
	return m
}
func diagnosticArray(value any) []any {
	if value == nil {
		return nil
	}
	if a, ok := value.([]any); ok {
		return a
	}
	data, e := json.Marshal(value)
	if e != nil {
		return nil
	}
	var a []any
	d := json.NewDecoder(strings.NewReader(string(data)))
	d.UseNumber()
	if d.Decode(&a) != nil {
		return nil
	}
	return a
}

// CauseMessage describes a cause that reports only its reason, as the checks of
// a configuration field do. It is empty for other reasons.
func CauseMessage(reason string) string {
	return map[string]string{
		"unknown_field":    "Unknown configuration field.",
		"missing_argument": "A required field is missing.",
		"invalid_type":     "Invalid value type.",
		"invalid_value":    "Invalid value.",
		"syntax_error":     "Invalid TOML syntax.",
	}[reason]
}

func publicCause(value map[string]any, operation string) []any {
	code, _ := value["code"].(string)
	details := diagnosticObject(value["details"])
	if details == nil {
		details = map[string]any{}
		for key, item := range value {
			if key != "id" {
				details[key] = item
			}
		}
	} else if target, ok := value["target"]; ok {
		copy := map[string]any{}
		for key, v := range details {
			copy[key] = v
		}
		merged := map[string]any{}
		for key, v := range diagnosticObject(details["target"]) {
			merged[key] = v
		}
		for key, v := range diagnosticObject(target) {
			merged[key] = v
		}
		copy["target"] = merged
		details = copy
	}
	message, _ := value["message"].(string)
	if message == "" {
		reason, _ := details["reason"].(string)
		if message = CauseMessage(reason); message == "" {
			message = "The dependency condition could not be described."
		}
	}
	projected := Public(&Error{Code: code, Message: message, Details: details, ExitCode: 3}, operation)
	status, _ := value["status"].(string)
	if status != "unknown" {
		status = "fail"
	}
	parents := diagnosticArray(value["caused_by"])
	if parents == nil {
		parents = []any{}
		for _, item := range diagnosticArray(projected.Details["causes"]) {
			child := diagnosticObject(item)
			if len(diagnosticArray(child["caused_by"])) == 0 {
				parents = append(parents, child["id"])
			}
		}
	}
	out := []any{map[string]any{"id": value["id"], "status": status, "message": message, "caused_by": parents, "remedies": projected.Details["remedies"], "code": code, "reason": projected.Details["reason"], "target": projected.Details["target"], "sources": projected.Details["sources"], "facts": projected.Details["facts"]}}
	return append(out, diagnosticArray(projected.Details["causes"])...)
}

func (r Remedy) MarshalJSON() ([]byte, error) {
	type wire Remedy
	if r.Effect == "" {
		r.Effect = "read"
	}
	if r.Argv == nil {
		r.Argv = []string{}
	}
	if r.RequiredInputs == nil {
		r.RequiredInputs = []string{}
	}
	return json.Marshal(wire(r))
}
