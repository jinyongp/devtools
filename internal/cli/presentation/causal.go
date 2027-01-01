package presentation

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
	"github.com/jinyongp/devtools/internal/protocol"
)

func causalErrorView(e map[string]any) (cliui.Document, bool) {
	details, _ := e["details"].(map[string]any)
	if details["phase"] == "parse" {
		return cliui.Document{}, false
	}
	causes, _ := details["causes"].([]any)
	facts, _ := details["facts"].(map[string]any)
	report, _ := details["report"].(map[string]any)
	if e["code"] == "config_format_required" && report != nil {
		return cliui.NewDocument(append([]cliui.Block{errorLine(text(e["message"]))}, formattingReviewBlocks(report)...)...), true
	}
	lastReadiness, _ := facts["last_readiness"].(map[string]any)
	if len(causes) == 0 && facts["owner"] == nil && facts["related_items"] == nil && facts["previous_id"] == nil && lastReadiness == nil && report == nil && details["reason"] != "output_exists" {
		return cliui.Document{}, false
	}
	target, _ := details["target"].(map[string]any)
	var roots []map[string]any
	for _, value := range causes {
		cause, _ := value.(map[string]any)
		if cause == nil {
			continue
		}
		if text(cause["message"]) == "" {
			message := protocol.CauseMessage(text(cause["reason"]))
			if message == "" {
				message = strings.ReplaceAll(text(cause["code"]), "_", " ")
			}
			cause["message"] = message
		}
		parents, _ := cause["caused_by"].([]any)
		if len(parents) == 0 {
			roots = append(roots, cause)
		}
	}
	if primary, ok := details["primary_cause_id"].(string); ok {
		for i, cause := range roots {
			if cause["id"] == primary && i > 0 {
				roots = append([]map[string]any{cause}, append(roots[:i], roots[i+1:]...)...)
				break
			}
		}
	}
	first := []cliui.Block{errorLine(text(e["message"]))}
	if len(roots) == 1 && text(roots[0]["message"]) != "" && roots[0]["message"] != e["message"] {
		first = append(first, cliui.Paragraph(cliui.Words(text(roots[0]["message"]))))
	}
	blocks := []cliui.Block{cliui.Stack(first...)}
	if report["scope"] != "storage" {
		blocks = append(blocks, errorScope(target, facts)...)
	}
	if len(roots) == 1 {
		root := roots[0]
		rootFacts, _ := root["facts"].(map[string]any)
		blocks = append(blocks, resourceFacts(rootFacts, text(root["message"]))...)
		blocks = append(blocks, causalLocations(root, target)...)
		blocks = append(blocks, diagnosticFacts(rootFacts)...)
	} else if len(roots) > 1 {
		for i, root := range roots {
			children := []cliui.Block{cliui.Paragraph(cliui.Words(fmt.Sprintf("%d. %s", i+1, text(root["message"]))))}
			rootFacts, _ := root["facts"].(map[string]any)
			children = append(children, resourceFacts(rootFacts, text(root["message"]))...)
			children = append(children, causalLocations(root, target)...)
			children = append(children, diagnosticFacts(rootFacts)...)
			blocks = append(blocks, cliui.Stack(children...))
		}
	}
	blocks = append(blocks, resourceFacts(facts, text(e["message"]))...)
	if lastReadiness != nil {
		blocks = append(blocks, cliui.Section(cliui.Literal("Last completed readiness check"), readinessBlocks(lastReadiness)...))
	}
	if details["reason"] == "output_exists" {
		if target["kind"] == "file" {
			blocks = append(blocks, cliui.Fields(cliui.Field{Label: cliui.Literal("Output"), Value: display(target["name"])}))
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("The existing file was preserved.")))
	}
	if len(roots) == 0 {
		blocks = append(blocks, causalLocations(details, target)...)
		blocks = append(blocks, diagnosticFacts(facts)...)
	}
	output := diagnosticOutput{blocks: blocks}
	output.addActions(details["remedies"])
	for _, root := range roots {
		output.addActions(root["remedies"])
	}
	if report != nil {
		switch {
		case report["scope"] == "storage":
			output.blocks = append(output.blocks, storageReportBlocks(report)...)
		case details["operation"] == "update" && report["storage"] != nil:
			storage, _ := report["storage"].(map[string]any)
			output.blocks = append(output.blocks, selectedFields(report, "version"))
			output.blocks = append(output.blocks, environmentUpgradeBlocks(storage)...)
		case report["changes"] != nil:
			if path := text(report["config_path"]); path != "" {
				output.blocks = append(output.blocks, selectedFields(report, "config_path"))
			}
			if rows, ok := report["changes"].([]any); ok && len(rows) > 0 {
				output.blocks = append(output.blocks, changeTable(rows))
			}
			if report["dry_run"] == true {
				output.blocks = append(output.blocks, cliui.Paragraph(cliui.Literal("No files were changed.")))
			}
		case report["commands"] != nil:
			diagnosis := doctorReport(report, false)
			output.blocks = append(output.blocks, diagnosis.blocks...)
			output.addActions(diagnosis.actions)
		default:
			if rows, ok := report["checks"].([]any); ok {
				output.add(rows, false)
			}
			output.addReportNotes(report)
		}
	}
	if facts["replayed"] == true {
		output.blocks = append(output.blocks, cliui.Paragraph(cliui.Literal("Saved result replayed.")))
	}
	output.blocks = append(output.blocks, recoveryNotes(details)...)
	output.blocks = append(output.blocks, launchRecoveryNotes(e, details, facts)...)
	if checks, ok := details["checks"].([]any); ok {
		covered := map[string]bool{}
		for _, cause := range roots {
			key, _ := json.Marshal([]any{cause["code"], cause["target"], cause["facts"]})
			covered[string(key)] = true
		}
		var remaining []any
		for _, value := range checks {
			check, _ := value.(map[string]any)
			key, _ := json.Marshal([]any{check["reason"], check["target"], check["facts"]})
			if !covered[string(key)] {
				remaining = append(remaining, value)
			}
		}
		output.blocks = append(output.blocks, unverifiedChecks(remaining)...)
	}
	return cliui.NewDocument(output.finish()...), true
}

func errorLine(message string) cliui.Block {
	return cliui.Paragraph(cliui.Text{Flow: cliui.Prose, Spans: []cliui.Span{{Text: "Error: ", Role: cliui.Failure}, {Text: message}}})
}

func errorScope(target, facts map[string]any) []cliui.Block {
	return errorScopeWithMode(target, facts, false)
}

func errorScopeWithMode(target, facts map[string]any, foreground bool) []cliui.Block {
	var fields []cliui.Field
	for _, pair := range [][2]string{{"remote_host", "Host"}, {"profile", "Profile"}, {"directory", "Directory"}, {"env", "Environment"}, {"bundle", "Bundle"}, {"mode", "Mode"}} {
		value, exists := target[pair[0]].(string)
		if pair[0] == "remote_host" {
			value, exists = facts[pair[0]].(string)
		}
		if !exists {
			continue
		}
		if pair[0] == "bundle" && (value == "" || value == "all" && target["_display_bundle_explicit"] != true) || pair[0] == "mode" && value == "foreground" && !foreground {
			continue
		}
		if pair[0] == "env" && value == "" {
			value = "common"
		}
		if value != "" {
			fields = append(fields, cliui.Field{Label: cliui.Literal(pair[1]), Value: cliui.Literal(value)})
		}
	}
	if len(fields) == 0 {
		return nil
	}
	return []cliui.Block{cliui.Fields(fields...)}
}

func resourceFacts(facts map[string]any, message string) []cliui.Block {
	var fields []cliui.Field
	add := func(label string, value any) {
		if value != nil && value != "" {
			fields = append(fields, cliui.Field{Label: cliui.Literal(label), Value: display(value)})
		}
	}
	if service := text(facts["service"]); service != "" && !mentionsTarget(message, service) {
		add("Service", service)
	}
	if port, exists := facts["port"]; exists {
		observation, _ := facts["port_observation"].(map[string]any)
		value := "Unavailable: the service assignment could not be read."
		if port != nil {
			condition := "TCP not checked"
			switch observation["status"] {
			case "free":
				condition = "no TCP listener"
			case "in_use":
				condition = "TCP in use"
			}
			value = fmt.Sprintf("%v (%s)", port, condition)
		}
		add("Port", value)
	}
	owner, _ := facts["owner"].(map[string]any)
	listener, _ := facts["listener"].(map[string]any)
	allocation, _ := facts["allocation"].(map[string]any)
	listenerText := listenerDescription(listener)
	if allocation != nil {
		add("Port allocation", portAllocationDescription(allocation))
	} else if owner != nil {
		value := "Unavailable: " + ownerReason(text(owner["reason"]))
		if owner["status"] == "verified" {
			name := text(owner["command"])
			if name == "" {
				name = "Controller"
			}
			kind := text(owner["kind"])
			if (kind == "managed" || kind == "foreground") && owner["execution_id"] != nil {
				value = name + " (" + kind + ")"
			} else {
				value = fmt.Sprintf("%s (%s, PID %v)", name, kind, owner["pid"])
			}
		} else if listenerText != "" {
			value = listenerText
		} else if owner["reason"] == "unsupported_owner_query" {
			value = "Unknown"
		}
		add("Owner", value)
	}
	if profile := text(facts["owner_profile"]); profile != "" {
		add("Owner project", profile+" "+text(facts["owner_directory"]))
	}
	add("Previous execution", facts["previous_id"])
	if owner["status"] == "verified" {
		add("Execution", owner["execution_id"])
	}
	if (owner["status"] == "verified" || allocation != nil) && listenerText != "" {
		add("Listener", listenerText)
	}
	if observed, ok := facts["observation"].(map[string]any); ok {
		if missing, ok := stringArray(observed["missing"]); ok && slices.Contains(missing, "execution_control") {
			add("Control", controlReason(text(observed["reason"])))
		}
	}
	add("Executable", facts["executable"])
	add("Expected", facts["expected_version"])
	add("Observed", facts["observed_version"])
	if facts["expected_revision"] != nil {
		add("Expected", facts["expected_revision"])
		add("Observed", facts["observed_revision"])
	}
	add("State", facts["state"])
	var blocks []cliui.Block
	if len(fields) > 0 {
		blocks = append(blocks, cliui.Fields(fields...))
	}
	if observation, ok := facts["port_observation"].(map[string]any); ok && observation["status"] == "unavailable" && facts["port"] != nil {
		blocks = append(blocks, cliui.Paragraph(cliui.Words("Observation incomplete: TCP could not be checked within the available permissions or deadline.")))
	}
	if items, ok := facts["related_items"].([]any); ok && len(items) > 0 {
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: []ViewColumn{{"id", "ID", ""}, {"state", "Lifecycle", ""}, {"completion_status", "Completion", ""}, {"execution_status", "Execution", ""}}}, items))
		for _, value := range items {
			item, _ := value.(map[string]any)
			if blockers, ok := item["blockers"].([]any); ok {
				blocks = append(blocks, conciseDiagnostics(blockers, false)...)
			}
		}
	}
	return blocks
}

func ownerReason(reason string) string {
	if description := map[string]string{"legacy_run": "the existing run has no ownership metadata.", "metadata_unavailable": "ownership metadata could not be read or verified.", "permission_denied": "permission to inspect the owner was denied.", "state_changed": "the run changed during observation.", "process_unavailable": "the existing run's process identity could not be inspected.", "deadline_exceeded": "the owner observation deadline elapsed.", "unsupported_owner_query": "no devtools execution was identified for this conflict."}[reason]; description != "" {
		return description
	}
	return "the owner could not be verified."
}

func listenerDescription(listener map[string]any) string {
	var result []string
	processes, _ := listener["processes"].([]any)
	for _, value := range processes {
		process, _ := value.(map[string]any)
		program := text(process["program"])
		if program == "" {
			program = "Process"
		}
		result = append(result, fmt.Sprintf("%s (PID %v)", program, process["pid"]))
	}
	return strings.Join(result, ", ")
}

func portAllocationDescription(allocation map[string]any) string {
	if allocation["kind"] == "global" {
		return "Global reservation " + text(allocation["name"])
	}
	return fmt.Sprintf("%s (%s, service %s)", text(allocation["profile"]), text(allocation["directory"]), text(allocation["name"]))
}

func controlReason(reason string) string {
	if value := map[string]string{
		"execution_not_registered":     "Unavailable: this run is not registered for remote stop.",
		"controller_lost":              "Unavailable: the execution controller was lost.",
		"controller_unavailable":       "Unavailable: the execution controller could not be reached.",
		"execution_scope_mismatch":     "Unavailable: the execution does not match this service claim.",
		"permission_denied":            "Unavailable: permission to inspect the owner was denied.",
		"migration_required":           "Unavailable: process records require a storage upgrade.",
		"no_verified_execution":        "No verified Devtools execution for this listener.",
		"not_running":                  "No active execution.",
		"assignment_missing":           "No port assignment.",
		"port_observation_unavailable": "TCP listener status could not be checked.",
		"tcp_probe_failed":             "TCP listener status could not be checked.",
		"deadline_exceeded":            "Inspection timed out.",
	}[reason]; value != "" {
		return value
	}
	return "Unavailable: " + ownerReason(reason)
}

func causalLocations(record, target map[string]any) []cliui.Block {
	if record["code"] == "port_run_active" || record["code"] == "port_in_use" {
		return nil
	}
	if text(target["config_path"]) == "" {
		return diagnosticLocations(record)
	}
	sources, _ := record["sources"].([]any)
	var blocks []cliui.Block
	for _, value := range sources {
		source, _ := value.(map[string]any)
		if source["kind"] != "config" {
			continue
		}
		path, _ := stringArray(source["path"])
		location := text(target["config_path"])
		if source["line"] != nil {
			location += fmt.Sprint(":", source["line"])
			if source["column"] != nil {
				location += fmt.Sprint(":", source["column"])
			}
		}
		if len(path) > 0 {
			location += " (" + strings.Join(path, ".") + ")"
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("At "+location+".")))
	}
	return blocks
}

func unverifiedChecks(checks []any) []cliui.Block {
	groups := map[string][]string{}
	var order []string
	seen := map[string]bool{}
	for _, value := range checks {
		check, _ := value.(map[string]any)
		if check["status"] != "unknown" {
			continue
		}
		facts, _ := check["facts"].(map[string]any)
		target, _ := check["target"].(map[string]any)
		name := text(facts["executable"])
		if name == "" {
			name = text(target["name"])
		}
		if name == "" {
			name = text(check["id"])
		}
		identity, _ := json.Marshal([]any{name, facts["expected_version"], facts["search_origin"], target["profile"], target["env"], check["blocked_by"]})
		if seen[string(identity)] {
			continue
		}
		seen[string(identity)] = true
		if expected := text(facts["expected_version"]); expected != "" {
			name += " (expected " + expected + ")"
		}
		reason := text(check["reason"])
		if _, ok := groups[reason]; !ok {
			order = append(order, reason)
		}
		groups[reason] = append(groups[reason], name)
	}
	var blocks []cliui.Block
	for _, reason := range order {
		explanation := map[string]string{"binding_unresolved": "their search environment depends on an unresolved binding", "environment_unresolved": "value authentication did not complete", "secret_search_environment": "their search PATH contains protected values", "deadline_exceeded": "the diagnosis deadline elapsed", "canceled": "diagnosis was canceled"}[reason]
		if explanation == "" {
			explanation = "the required observation could not complete"
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Words("Unverified checks: "+strings.Join(groups[reason], ", ")+" ("+explanation+").")))
	}
	return blocks
}

func diagnosisPurposeView(d Definition, data map[string]any) cliui.Document {
	if d.Command == "diagnostics" {
		return aggregateDiagnosisView(data)
	}
	if d.Command == "doctor" {
		if data["scope"] == "storage" {
			return cliui.NewDocument(storageReportBlocks(data)...)
		}
		return cliui.NewDocument(doctorReport(data, true).finish()...)
	}
	state := "Unverified"
	if data["ready"] == true {
		state = "Ready"
	} else if data["ready"] == false {
		state = "Not ready"
	}
	if data["valid"] == true {
		state = "Valid"
	} else if data["valid"] == false {
		state = "Invalid"
	}
	if data["available"] == true {
		state = "Available"
	} else if data["available"] == false {
		state = "Unavailable"
	}
	if readiness, ok := data["readiness"].(map[string]any); ok {
		if readiness["ready"] == true {
			state = "Ready"
		} else if readiness["ready"] == false {
			state = "Not ready"
		}
	}
	if data["ready_configured"] == false {
		state = "Not configured"
	}
	role := cliui.Primary
	switch state {
	case "Ready", "Valid", "Available":
		role = cliui.Success
	case "Not ready", "Invalid":
		role = cliui.Failure
	case "Unverified", "Unavailable":
		role = cliui.Warning
	}
	blocks := []cliui.Block{stateHeading(d.Title, state, role)}
	blocks = append(blocks, scope(data, map[string]bool{})...)
	if d.Command == "config check" {
		if path := text(data["config_path"]); path != "" {
			blocks = append(blocks, cliui.Fields(cliui.Field{Label: cliui.Literal("Directory"), Value: cliui.Literal(filepath.Dir(path))}, cliui.Field{Label: cliui.Literal("Input"), Value: cliui.Literal(path)}))
		}
	}
	blocks = append(blocks, selectedFields(data, "id", "name", "port"))
	for _, key := range []string{"checks"} {
		if rows, ok := data[key].([]any); ok {
			blocks = append(blocks, conciseDiagnostics(rows, false)...)
		}
	}
	if readiness, ok := data["readiness"].(map[string]any); ok {
		blocks = append(blocks, readinessBlocks(readiness)...)
	}
	blocks = append(blocks, inventoryNotes(data)...)
	return cliui.NewDocument(blocks...)
}

func readinessBlocks(readiness map[string]any) []cliui.Block {
	if readiness["ready"] == true {
		return nil
	}
	message := "The configured readiness condition has not been satisfied."
	switch text(readiness["reason"]) {
	case "not_configured":
		message = "No readiness check is configured."
	case "probe_timeout":
		message = "The readiness check timed out."
	case "probe_failed":
		message = "The readiness check failed."
	case "probe_execution_failed":
		message = "The readiness check could not start."
		switch text(readiness["failure_code"]) {
		case "executable_not_found":
			message = "The readiness check executable could not be found or run."
		case protocol.ExecutableDependencyMissing:
			message = "Check that the readiness executable's script interpreter or runtime loader is installed."
		case "invalid_argument":
			message = "The readiness executable or its arguments are invalid for this launcher."
		case "unsupported_platform":
			message = "This platform cannot manage the readiness executable. Use the native environment for the executable."
		}
	}
	blocks := []cliui.Block{cliui.Paragraph(cliui.Words(message))}
	if code := readiness["exit_code"]; code != nil && fmt.Sprint(code) != "0" {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("Readiness check exit code: "+fmt.Sprint(code))))
	}
	return blocks
}

func doctorReport(data map[string]any, heading bool) diagnosticOutput {
	var blocks []cliui.Block
	if heading {
		state, role := stateLabel(text(data["state"]))
		blocks = append(blocks, stateHeading("Doctor", state, role))
	}
	target := map[string]any{}
	for _, key := range []string{"profile", "directory", "_display_bundle_explicit"} {
		if value, ok := data[key]; ok {
			target[key] = value
		}
	}
	commands, _ := data["commands"].([]any)
	if len(commands) == 1 {
		command, _ := commands[0].(map[string]any)
		if env, ok := command["env"].(string); ok {
			target["env"] = env
		}
		if bundle, ok := command["selection"].(string); ok {
			target["bundle"] = bundle
		}
	}
	if mode := text(data["mode"]); mode != "" {
		target["mode"] = mode
	}
	blocks = append(blocks, errorScopeWithMode(target, nil, true)...)
	blocks = []cliui.Block{cliui.Stack(blocks...)}
	var failed, actions []any
	affected := map[string][]string{}
	checkIdentity := func(check map[string]any) string {
		identity, _ := json.Marshal([]any{check["reason"], check["target"], check["facts"], check["sources"], check["status"], check["message"], check["blocked_by"], check["diagnostic"]})
		return string(identity)
	}
	if checks, ok := data["checks"].([]any); ok {
		failed = append(failed, checks...)
	}
	for _, value := range commands {
		command, _ := value.(map[string]any)
		if checks, ok := command["checks"].([]any); ok {
			failed = append(failed, checks...)
			for _, value := range checks {
				check, _ := value.(map[string]any)
				if check["status"] == "fail" {
					id := checkIdentity(check)
					name := text(command["name"])
					if names := affected[id]; len(names) == 0 || names[len(names)-1] != name {
						affected[id] = append(names, name)
					}
				}
			}
		}
	}
	seen := map[string]bool{}
	for _, value := range failed {
		check, _ := value.(map[string]any)
		if check["status"] == "unknown" || check["status"] == "fail" {
			if remedies, ok := check["remedies"].([]any); ok {
				actions = append(actions, remedies...)
			}
		}
		if check["status"] != "fail" {
			continue
		}
		facts, _ := check["facts"].(map[string]any)
		identity := checkIdentity(check)
		if seen[identity] {
			continue
		}
		seen[identity] = true
		message := text(check["message"])
		if target, ok := check["target"].(map[string]any); ok {
			if name := text(target["name"]); name != "" && !mentionsTarget(message, name) {
				message = name + ": " + message
			}
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Words(message)))
		blocks = append(blocks, observationDiagnosticBlocks(check["diagnostic"])...)
		if names := affected[identity]; len(commands) > 1 && len(names) > 0 {
			blocks = append(blocks, cliui.Paragraph(cliui.Words("Commands: "+strings.Join(names, ", ")+".")))
		}
		blocks = append(blocks, resourceFacts(facts, text(check["message"]))...)
		blocks = append(blocks, causalLocations(check, map[string]any{"config_path": data["config_path"]})...)
	}
	blocks = append(blocks, unverifiedChecks(failed)...)
	blocks = append(blocks, recoveryNotes(data)...)
	var shown []any
	for _, value := range commands {
		command, _ := value.(map[string]any)
		if data["ready"] == true || command["state"] != "ready" {
			shown = append(shown, value)
		}
	}
	if len(shown) > 0 {
		columns := []ViewColumn{{"name", "Command", ""}, {"state", "Status", "check_state"}}
		if len(commands) > 1 {
			columns = []ViewColumn{{"name", "Command", ""}, {"env", "Environment", ""}, {"state", "Status", "check_state"}}
		}
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: columns}, shown))
	}
	if ready := len(commands) - len(shown); ready > 0 {
		message := "1 other command is ready."
		if ready > 1 {
			message = fmt.Sprintf("%d other commands are ready.", ready)
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Styled(message, cliui.Muted)))
	}
	blocks = append(blocks, dockerModeNote(data["checks"])...)
	output := diagnosticOutput{blocks: blocks, actions: actions}
	output.addReportNotes(data)
	return output
}

// dockerModeNote shows the Compose targets the host binary left unchecked and
// the one command that checks them in the devtools service.
func dockerModeNote(checks any) []cliui.Block {
	list, _ := checks.([]any)
	for _, value := range list {
		check, _ := value.(map[string]any)
		if check["reason"] != "docker_mode" {
			continue
		}
		blocks := []cliui.Block{cliui.Paragraph(cliui.Styled("Not checked on the host: "+text(check["message"]), cliui.Muted))}
		remedies, _ := check["remedies"].([]any)
		for _, value := range remedies {
			remedy, _ := value.(map[string]any)
			argv := []string{}
			words, _ := remedy["argv"].([]any)
			for _, word := range words {
				argv = append(argv, text(word))
			}
			if command, err := cliui.CommandLine(argv); err == nil {
				blocks = append(blocks, command)
			}
		}
		return blocks
	}
	return nil
}
