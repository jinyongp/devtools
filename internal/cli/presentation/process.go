package presentation

import (
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
)

func processStatusView(item, values map[string]any) cliui.Document {
	state, role := inventoryState(text(item["state"]))
	blocks := []cliui.Block{stateHeading(text(item["command"]), state, role)}
	var fields []cliui.Field
	control, _ := item["control"].(map[string]any)
	if label := processControlLabel(control); label != "" {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Control"), Value: cliui.Literal(label)})
	}
	cleanup, _ := item["cleanup"].(map[string]any)
	if label := processCleanupLabel(cleanup); label != "" && cleanup["state"] != "not_requested" {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Cleanup"), Value: cliui.Literal(label)})
	}
	readiness, _ := item["readiness"].(map[string]any)
	if item["ready_configured"] == true || readiness != nil {
		label := cliui.Literal("No recorded check")
		if readiness != nil {
			label = inventoryCell(item, ViewColumn{Path: "readiness", Display: "readiness"})
		}
		fields = append(fields, cliui.Field{Label: cliui.Literal("Last readiness"), Value: label})
	}
	if code := item["exit_code"]; code != nil {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Exit code"), Value: display(code)})
	}
	reason := text(item["reason"])
	switch reason {
	case "", "supervisor_lost", "supervisor_unavailable", "nonzero_exit", "stop_requested":
	default:
		fields = append(fields, cliui.Field{Label: cliui.Literal("Reason"), Value: cliui.Literal(title(reason))})
	}
	blocks = append(blocks, cliui.Fields(fields...))
	if readiness != nil && readiness["reason"] != "not_configured" {
		blocks = append(blocks, readinessBlocks(readiness)...)
	}
	if problem := valueObservationProblem(values); len(problem) != 0 {
		blocks = append(blocks, problem...)
	} else if values["state"] == "pending" {
		blocks = append(blocks, cliui.Paragraph(cliui.Styled("Value inputs changed since launch.", cliui.Warning)))
	} else if values["state"] == "unknown" && item["state"] == "running" {
		blocks = append(blocks, cliui.Paragraph(cliui.Styled("Value delivery is unverified.", cliui.Warning)))
	}
	if update, ok := item["value_apply"].(map[string]any); ok {
		switch update["state"] {
		case "requested", "paused", "failed":
			label := title(text(update["state"]))
			if reason := text(update["reason"]); reason != "" {
				label += " (" + strings.ReplaceAll(reason, "_", " ") + ")"
			}
			blocks = append(blocks, cliui.Fields(cliui.Field{Label: cliui.Literal("Automatic value update"), Value: cliui.Literal(label)}))
		}
		blocks = append(blocks, selectedFields(update, "next_id"))
	}
	return cliui.NewDocument(append(blocks, selectedFields(item, "id", "profile", "directory", "mode", "started_at", "ended_at", "previous_id"))...)
}

func processControlLabel(control map[string]any) string {
	switch control["state"] {
	case "lost":
		return "Controller lost"
	case "unavailable":
		return "Controller unavailable"
	case "ended":
		if control["restart"] == true {
			return "Restart available"
		}
	case "available":
		var actions []string
		for _, action := range [][2]string{{"stop", "stop"}, {"restart", "restart"}, {"check", "check readiness"}} {
			if control[action[0]] == true {
				actions = append(actions, action[1])
			}
		}
		if len(actions) != 0 {
			return "Available (" + strings.Join(actions, ", ") + ")"
		}
		return "Available"
	}
	return ""
}

func processCleanupLabel(cleanup map[string]any) string {
	state := map[string]string{"unknown": "Unverified", "complete": "Verified", "pending": "Pending", "not_requested": "Not requested"}[text(cleanup["state"])]
	scope := map[string]string{"process_group": "process group", "windows_job": "Windows Job", "unknown": "scope unknown"}[text(cleanup["scope"])]
	if state != "" && scope != "" {
		return state + " (" + scope + ")"
	}
	return state
}

func savedExecutionRequestView(label string, receipt map[string]any) cliui.Document {
	state := text(receipt["state"])
	role := cliui.Primary
	if state == "pending" {
		role = cliui.Warning
	}
	blocks := []cliui.Block{stateHeading(label, title(state), role), selectedFields(receipt, "request_id")}
	result, _ := receipt["result"].(map[string]any)
	if changed, ok := result["changed"].(bool); ok {
		message := "No changes recorded."
		if changed {
			message = "Changes recorded."
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Literal(message)))
	}
	if item, ok := result["item"].(map[string]any); ok {
		state, role := inventoryState(text(item["state"]))
		cleanup, _ := item["cleanup"].(map[string]any)
		fields := []cliui.Field{
			{Label: cliui.Literal("State"), Value: cliui.Styled(state, role)},
			{Label: cliui.Literal("Execution ID"), Value: display(item["id"])},
		}
		if label := processCleanupLabel(cleanup); label != "" && cleanup["state"] != "not_requested" {
			fields = append(fields, cliui.Field{Label: cliui.Literal("Cleanup"), Value: cliui.Literal(label)})
		}
		blocks = append(blocks, cliui.Section(cliui.Literal("Recorded execution"), cliui.Fields(fields...),
			selectedFields(item, "command", "profile", "directory", "previous_id", "exit_code")))
	}
	if items, _ := result["items"].([]any); len(items) != 0 {
		blocks = append(blocks, selectedFields(result, "profile", "directory", "action"))
		blocks = append(blocks, cliui.Section(cliui.Literal("Recorded results"), inventoryTable(inventoryLayout{columns: []ViewColumn{
			{"command", "Command", ""}, {"status", "Result", "state"}, {"item.id", "Execution ID", "optional"}, {"condition.message", "Issue", "optional"},
		}}, items)))
	}
	return cliui.NewDocument(blocks...)
}

func processCleanupErrorView(e, details map[string]any) (cliui.Document, bool) {
	if e["code"] != "process_cleanup_unknown" || details["operation"] != "command run" {
		return cliui.Document{}, false
	}
	facts, _ := details["facts"].(map[string]any)
	cleanup, _ := facts["cleanup"].(map[string]any)
	label := processCleanupLabel(cleanup)
	if label == "" {
		return cliui.Document{}, false
	}
	target, _ := details["target"].(map[string]any)
	blocks := []cliui.Block{errorLine(text(e["message"])), cliui.Fields(
		cliui.Field{Label: cliui.Literal("Execution ID"), Value: display(target["id"])},
		cliui.Field{Label: cliui.Literal("Cleanup"), Value: cliui.Literal(label)},
	)}
	blocks = append(blocks, errorScope(target, nil)...)
	if details["effects"] == "unknown" {
		message := "Preparation may have saved port assignments or changed network settings."
		switch details["phase"] {
		case "stop_previous":
			message = "The stop request may have affected the previous execution."
		case "recover":
			message = "Recovery may have stopped some processes from the previous execution."
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Words(message)))
	} else if details["effects"] != "none" {
		blocks = append(blocks, recoveryNotes(details)...)
	}
	if actions, valid := actionBlocks(details["remedies"]); valid {
		blocks = append(blocks, actions...)
	}
	return cliui.NewDocument(blocks...), true
}
