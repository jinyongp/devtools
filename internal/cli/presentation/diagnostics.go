package presentation

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
	"github.com/jinyongp/devtools/internal/protocol"
)

// Text diagnostics answer what happened and what to do. The JSON contract owns
// parser offsets, machine retry codes and the complete diagnostic record.
func conciseError(e map[string]any, inputs []InputHint) cliui.Document {
	details, _ := e["details"].(map[string]any)
	if document, handled := processCleanupErrorView(e, details); handled {
		return document
	}
	if document, handled := causalErrorView(e); handled {
		return document
	}
	target, _ := details["target"].(map[string]any)
	facts, _ := details["facts"].(map[string]any)
	reason, _ := details["reason"].(string)
	message, _ := e["message"].(string)
	name, _ := target["name"].(string)
	kind, _ := target["kind"].(string)
	phase, _ := details["phase"].(string)
	field, _ := facts["field"].(string)
	var guidance string
	if text(facts["condition_kind"]) == "target" && field != "" {
		guidance = fmt.Sprintf("Review the changed field ‘%s’ before saving the draft.", field)
	}
	if phase == "parse" {
		for _, input := range inputs {
			if input.Name != field {
				continue
			}
			// Argument and option names can coincide. The parser's sentence
			// identifies which declaration failed, without inspecting raw argv.
			if input.Option != strings.Contains(message, "--"+field) {
				continue
			}
			if reason == "missing_argument" && name != "" {
				if input.Option {
					message = fmt.Sprintf("'%s' requires --%s.", name, field)
				} else {
					message = fmt.Sprintf("'%s' requires a %s argument.", name, field)
				}
			}
			// Handler-level input-combination errors also use parse/invalid_value.
			// Only the parser's pattern failures carry a validation rule; keep
			// semantic guidance such as the configured-command/direct-exec choice.
			_, patternFailure := facts["rule"].(string)
			if reason == "invalid_value" && !input.Option && patternFailure {
				message = fmt.Sprintf("Invalid value for argument '%s'. %s", field, input.Rule)
			}
			if (reason == "missing_argument" || reason == "missing_option_value") && len(input.Choices) > 0 {
				guidance = "Choose " + joinChoices(input.Choices) + "."
			}
			break
		}
	}
	switch reason {
	case "unknown_command":
		if name != "" {
			message = fmt.Sprintf("Unknown command %q.", name)
		}
	case "unknown_option":
		if field, ok := facts["field"].(string); ok && field != "" {
			if !strings.HasPrefix(field, "-") {
				field = "--" + field
			}
			message = fmt.Sprintf("Unknown option %s.", field)
			if name != "" && name != "devtools" {
				message = fmt.Sprintf("Unknown option %s for '%s'.", field, name)
			}
		}
	}
	remote := aboutRemote(text(e["code"]), facts)
	if !remote && name != "" && kind != "" && name != text(details["operation"]) && reason != "unknown_command" && reason != "unknown_option" && !mentionsTarget(message, name) {
		label, known := map[string]string{"command": "", "profile": "Profile ", "variable": "Variable ", "secret": "Secret ", "environment": "Environment ", "process": "Process ", "execution": "Execution "}[kind]
		if !known {
			label = "Resource "
		}
		message = fmt.Sprintf("%s'%s': %s", label, name, message)
	}
	blocks := []cliui.Block{cliui.Paragraph(cliui.Text{Spans: []cliui.Span{
		{Text: "Error: ", Role: cliui.Failure}, {Text: message},
	}, Flow: cliui.Prose})}
	if guidance != "" {
		blocks = append(blocks, cliui.Paragraph(cliui.Words(guidance)))
	}
	suggested, _ := stringArray(facts["suggestions"])
	correction := (reason == "unknown_command" || reason == "unknown_option") && len(suggested) > 0
	if correction {
		choices := make([]string, len(suggested))
		for i, candidate := range suggested {
			if reason == "unknown_option" {
				candidate = "--" + candidate
			}
			choices[i] = fmt.Sprintf("%q", candidate)
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Words("Did you mean "+strings.Join(choices, " or ")+"?")))
	}
	// Scope is useful for a failed operation, but adds nothing to a parse typo.
	if remote {
		// The message has it all.
	} else if text(facts["provider"]) != "" {
		blocks = append(blocks, syncErrorBlocks(target, facts)...)
	} else if reason != "unknown_command" && reason != "unknown_option" {
		blocks = append(blocks, errorScope(target, facts)...)
		blocks = append(blocks, selectedFields(target, "config_path"))
		blocks = append(blocks, diagnosticLocations(details)...)
		blocks = append(blocks, diagnosticFacts(facts)...)
	}
	blocks = append(blocks, remoteFacts(facts)...)
	if !remote {
		blocks = append(blocks, recoveryNotes(details)...)
		blocks = append(blocks, launchRecoveryNotes(e, details, facts)...)
	}
	if conflicts, ok := facts["import_items"].([]any); ok && len(conflicts) > 0 {
		var names []string
		for _, value := range conflicts {
			if item, ok := value.(map[string]any); ok {
				if key, ok := item["key"].(string); ok && key != "" {
					names = append(names, key)
				}
			}
		}
		if len(names) > 0 {
			blocks = append(blocks, cliui.Paragraph(cliui.Words("Conflicting keys: "+strings.Join(names, ", ")+".")))
		}
	}
	if outcomes, ok := facts["outcomes"].([]any); ok && text(facts["provider"]) == "" {
		for _, value := range outcomes {
			if outcome, ok := value.(map[string]any); ok {
				name, _ := outcome["command"].(string)
				if name == "" {
					name, _ = outcome["name"].(string)
				}
				state, _ := outcome["state"].(string)
				if name != "" && state != "" {
					switch {
					case outcome["kind"] == "assignment" && state == "committed":
						name, state = "Port assignment for "+name, "saved"
					case outcome["kind"] == "backend" && state == "not_attempted":
						state = "not started"
					}
					blocks = append(blocks, cliui.Fields(cliui.Field{Label: cliui.Literal(name), Value: cliui.Literal(strings.ReplaceAll(state, "_", " "))}))
				}
			}
		}
	}
	result := diagnosticOutput{blocks: blocks}
	if !correction {
		result.addActions(details["remedies"])
	}
	for _, key := range []string{"checks", "causes", "warnings", "issues", "items"} {
		if rows, ok := details[key].([]any); ok && len(rows) > 0 {
			result.add(rows, false)
		}
	}
	if report, ok := details["report"].(map[string]any); ok {
		for _, key := range []string{"checks", "issues", "commands"} {
			if rows, ok := report[key].([]any); ok {
				result.add(rows, false)
			}
		}
	}
	return cliui.NewDocument(result.finish()...)
}

func mentionsTarget(message, name string) bool {
	// A substring such as "env" in "environment" does not identify the target.
	return strings.Contains(" "+message+" ", " "+name+" ") || strings.Contains(message, "'"+name+"'") || strings.Contains(message, fmt.Sprintf("%q", name))
}

func joinChoices(choices []string) string {
	if len(choices) == 1 {
		return choices[0]
	}
	return strings.Join(choices[:len(choices)-1], ", ") + " or " + choices[len(choices)-1]
}

func recoveryNotes(details map[string]any) []cliui.Block {
	var result []cliui.Block
	effects, _ := details["effects"].(string)
	requestID, _ := details["request_id"].(string)
	if requestID == "" {
		if target, ok := details["target"].(map[string]any); ok {
			requestID, _ = target["request_id"].(string)
		}
	}
	switch effects {
	case "committed":
		result = append(result, cliui.Paragraph(cliui.Words("The changes were saved.")))
	case "partial":
		result = append(result, cliui.Paragraph(cliui.Words("Some changes were applied.")))
	case "unknown":
		result = append(result, cliui.Paragraph(cliui.Words("Changes may have been applied. Check the current state before trying again.")))
	}
	if effects == "partial" || effects == "unknown" {
		if requestID != "" && details["retry"] != "same_request" {
			result = append(result, cliui.Fields(cliui.Field{Label: cliui.Literal("Request ID"), Value: cliui.Literal(requestID)}))
		}
	}
	if retry, _ := details["retry"].(string); retry == "same_request" {
		message := "Retry using the same request ID."
		if requestID != "" {
			message = "Retry using the same request ID: " + requestID
		}
		result = append(result, cliui.Paragraph(cliui.Literal(message)))
	} else if retry == "inspect_first" && effects != "unknown" {
		result = append(result, cliui.Paragraph(cliui.Words("Check the current state before trying again.")))
	}
	return result
}

func launchRecoveryNotes(e, details, facts map[string]any) []cliui.Block {
	operation, _ := details["operation"].(string)
	if operation != "process start" && operation != "process restart" {
		return nil
	}
	code, _ := e["code"].(string)
	if code != "execution_failed" && code != "process_not_running" && code != "launch_outcome_unknown" {
		return nil
	}
	if phase, _ := details["phase"].(string); phase != "observe" {
		return nil
	}
	var out []cliui.Block
	target, _ := details["target"].(map[string]any)
	current, _ := target["id"].(string)
	previous, _ := facts["previous_id"].(string)
	if previous != "" && current != "" {
		out = append(out, cliui.Fields(cliui.Field{Label: cliui.Literal("Previous execution"), Value: cliui.Literal(previous)}, cliui.Field{Label: cliui.Literal("New execution"), Value: cliui.Literal(current)}))
	}
	if outage, _ := facts["outage"].(bool); outage {
		message := "Recorded service gap: the previous execution stopped and the replacement did not start."
		if code == "launch_outcome_unknown" {
			message = "The previous execution stopped; the replacement outcome is unknown."
		}
		out = append(out, cliui.Paragraph(cliui.Words(message)))
	}
	if replayed, _ := facts["replayed"].(bool); replayed {
		out = append(out, cliui.Paragraph(cliui.Words("Saved result replayed. Check current state separately before choosing a new request UUID.")))
	}
	return out
}

type diagnosticOutput struct {
	blocks  []cliui.Block
	actions []any
}

func (d *diagnosticOutput) addActions(value any) {
	if actions, ok := value.([]any); ok {
		d.actions = append(d.actions, actions...)
	}
}

func (d diagnosticOutput) finish() []cliui.Block {
	if next, ok := actionBlocks(d.actions); ok {
		return append(d.blocks, next...)
	}
	return d.blocks
}

func conciseDiagnostics(rows []any, showPassed bool) []cliui.Block {
	var result diagnosticOutput
	result.add(rows, showPassed)
	return result.finish()
}

// Diagnostic records contribute their explanation before any recovery actions.
func (d *diagnosticOutput) add(rows []any, showPassed bool) {
	for _, value := range rows {
		row, ok := value.(map[string]any)
		if !ok {
			if message, ok := value.(string); ok && message != "" {
				d.blocks = append(d.blocks, cliui.Paragraph(cliui.Words(message)))
			}
			continue
		}
		status, _ := row["status"].(string)
		if !showPassed && (status == "pass" || status == "not_applicable" || status == "skipped") {
			continue
		}
		message, _ := row["message"].(string)
		if message == "" {
			reason, _ := row["reason"].(string)
			message = protocol.CauseMessage(reason)
		}
		if message == "" {
			// Public causes may expose only a code/reason; show a readable label.
			for _, key := range []string{"code", "reason", "name", "id"} {
				if text, ok := row[key].(string); ok && text != "" {
					message = strings.ReplaceAll(text, "_", " ")
					if text == "unknown" {
						message = "The cause could not be determined."
					}
					break
				}
			}
		}
		if message != "" {
			if key, ok := row["key"].(string); ok && key != "" {
				message = key + ": " + message
			} else if section, ok := row["section"].(string); ok && section != "" {
				message = section + ": " + message
			}
			if target, ok := row["target"].(map[string]any); ok {
				if name, ok := target["name"].(string); ok && name != "" && name != row["id"] && !strings.Contains(message, name) {
					message += " (" + name + ")"
				}
			}
			label, role := stateLabel(status)
			if status == "" {
				label = ""
			}
			text := cliui.Text{Flow: cliui.Prose}
			if label != "" {
				text.Spans = append(text.Spans, cliui.Span{Text: label + "  ", Role: role})
			}
			text.Spans = append(text.Spans, cliui.Span{Text: message})
			d.blocks = append(d.blocks, cliui.Paragraph(text))
		}
		d.blocks = append(d.blocks, diagnosticLocations(row)...)
		d.blocks = append(d.blocks, observationDiagnosticBlocks(row["diagnostic"])...)
		facts, _ := row["facts"].(map[string]any)
		d.blocks = append(d.blocks, diagnosticFacts(facts)...)
		for _, key := range []string{"checks", "causes", "issues", "warnings"} {
			if nested, ok := row[key].([]any); ok {
				d.add(nested, showPassed)
			}
		}
		// Aggregate diagnostics wrap public error details in each subsystem issue.
		// Keep their recovery guidance without exposing the wrapper's metadata.
		if details, ok := row["details"].(map[string]any); ok {
			facts, _ := details["facts"].(map[string]any)
			d.blocks = append(d.blocks, diagnosticLocations(details)...)
			d.blocks = append(d.blocks, diagnosticFacts(facts)...)
			d.blocks = append(d.blocks, recoveryNotes(details)...)
			for _, key := range []string{"checks", "causes", "issues", "warnings"} {
				if nested, ok := details[key].([]any); ok {
					d.add(nested, showPassed)
				}
			}
			d.addActions(details["remedies"])
		}
		d.addActions(row["remedies"])
	}
}

func diagnosticLocations(record map[string]any) []cliui.Block {
	sources, _ := record["sources"].([]any)
	var result []cliui.Block
	for _, value := range sources {
		source, ok := value.(map[string]any)
		if !ok || source["kind"] != "config" && source["kind"] != "dotenv" && source["kind"] != "json" {
			continue
		}
		path, _ := stringArray(source["path"])
		var parts []string
		if len(path) > 0 {
			location := strings.Join(path, ".")
			if source["kind"] == "json" {
				location = ""
				for _, field := range path {
					if _, err := strconv.ParseUint(field, 10, 64); err == nil {
						location += "[" + field + "]"
					} else {
						if location != "" {
							location += "."
						}
						location += field
					}
				}
			}
			parts = append(parts, location)
		}
		if line, ok := source["line"]; ok && fmt.Sprint(line) != "0" {
			parts = append(parts, "line "+fmt.Sprint(line))
			if column, ok := source["column"]; ok && fmt.Sprint(column) != "0" {
				parts = append(parts, "column "+fmt.Sprint(column))
			}
		}
		if len(parts) > 0 {
			result = append(result, cliui.Paragraph(cliui.Literal("At "+strings.Join(parts, ", ")+".")))
		}
	}
	return result
}

// Render facts that explain a correction or a directly observed blocker.
func diagnosticFacts(facts map[string]any) []cliui.Block {
	var result []cliui.Block
	if listener, ok := facts["listener"].(map[string]any); ok && facts["owner"] == nil && facts["allocation"] == nil {
		value := listenerDescription(listener)
		if value == "" {
			value = "Process could not be identified."
		}
		result = append(result, cliui.Fields(cliui.Field{Label: cliui.Literal("TCP listeners on this port"), Value: cliui.Literal(value)}))
	}
	expected, _ := facts["expected_type"].(string)
	observed, _ := facts["observed_type"].(string)
	if expected != "" && observed != "" {
		result = append(result, cliui.Paragraph(cliui.Words(fmt.Sprintf("Expected %s; received %s.", expected, observed))))
	}
	number := func(key string) (string, bool) {
		n, ok := facts[key].(json.Number)
		if !ok {
			return "", false
		}
		_, err := strconv.ParseUint(string(n), 10, 64)
		return string(n), err == nil
	}
	count, countOK := number("observed")
	limit, limitOK := number("limit")
	if countOK && limitOK {
		kind, _ := facts["limit_kind"].(string)
		label := map[string]string{"patterns": "patterns", "pattern_bytes": "bytes per pattern", "total_pattern_bytes": "total pattern bytes", "states": "matcher states", "outputs_per_state": "outputs per matcher state"}[kind]
		if label == "" {
			if role, _ := facts["input_role"].(string); role != "" {
				label = role + " input bytes"
			}
		}
		if label != "" {
			prefix := "Observed"
			if exact, ok := facts["observed_exact"].(bool); ok && !exact {
				prefix = "Read at least"
			}
			result = append(result, cliui.Paragraph(cliui.Words(fmt.Sprintf("%s %s %s; limit %s.", prefix, count, label, limit))))
		}
	}
	return result
}
