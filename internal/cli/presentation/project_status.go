package presentation

import (
	"fmt"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
)

// composeBlocks shows the Compose services Docker mode runs and the
// addresses that reach them.
func composeBlocks(value any) []cliui.Block {
	docker, _ := value.(map[string]any)
	var blocks []cliui.Block
	if services, _ := docker["services"].([]any); len(services) > 0 {
		columns := []ViewColumn{{"command", "Command", ""}, {"service", "Service", ""}, {"state", "State", "state"}}
		for _, value := range services {
			if service, _ := value.(map[string]any); text(service["health"]) != "" {
				columns = append(columns, ViewColumn{"health", "Health", ""})
				break
			}
		}
		blocks = append(blocks, cliui.Section(cliui.Literal("Compose services"), inventoryTable(inventoryLayout{columns: columns, adaptive: true}, services)))
	}
	ingress, _ := docker["ingress"].(map[string]any)
	var fields []cliui.Field
	proxies, _ := ingress["proxies"].([]any)
	for _, value := range proxies {
		proxy, _ := value.(map[string]any)
		if url := text(proxy["url"]); url != "" {
			fields = append(fields, cliui.Field{Label: cliui.Literal(text(proxy["name"])), Value: cliui.Literal(url)})
		}
	}
	if url := text(ingress["dashboard"]); url != "" {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Dashboard"), Value: cliui.Literal(url)})
	}
	if len(fields) > 0 {
		blocks = append(blocks, cliui.Section(cliui.Literal("Addresses"), cliui.Fields(fields...)))
	}
	// A condition with a command is shown with the next actions.
	if condition, _ := ingress["condition"].(map[string]any); text(condition["message"]) != "" {
		if next, _ := condition["next"].([]any); len(next) == 0 {
			blocks = append(blocks, cliui.Paragraph(cliui.Literal(text(condition["message"]))))
		}
	}
	return blocks
}

func projectInspectionView(data map[string]any) cliui.Document {
	blocks := []cliui.Block{cliui.Heading(cliui.Literal("Project status"), 1)}
	blocks = append(blocks, selectedFields(data, "profile", "directory"))
	if data["complete"] == false {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("Inspection incomplete. Available observations are shown below.")))
	}
	items, _ := data["items"].([]any)
	seen := map[string]bool{}
	var interrupted []any
	for _, value := range items {
		item, _ := value.(map[string]any)
		cleanup, _ := item["cleanup"].(map[string]any)
		if cleanup["state"] == "unknown" && (item["state"] == "interrupted" || item["ended_at"] != nil) {
			interrupted = append(interrupted, map[string]any{"command": item["command"], "state": item["state"], "cleanup": processCleanupLabel(cleanup), "id": item["id"]})
			seen[text(item["id"])] = true
		}
	}
	if len(interrupted) != 0 {
		blocks = append(blocks, cliui.Section(cliui.Literal("Unverified execution cleanup"), inventoryTable(inventoryLayout{columns: []ViewColumn{
			{"command", "Command", ""}, {"state", "State", "state"}, {"cleanup", "Cleanup", ""}, {"id", "Execution ID", ""},
		}}, interrupted)))
	}
	observations, _ := data["observations"].([]any)
	rows := []any{}
	showListener, showOwner := false, false
	for _, value := range observations {
		observed, _ := value.(map[string]any)
		owner, _ := observed["owner"].(map[string]any)
		listener, _ := observed["listener"].(map[string]any)
		observation, _ := observed["port_observation"].(map[string]any)
		listenerText := listenerDescription(listener)
		if listenerText == "" && observation["status"] == "in_use" {
			listenerText = "Unknown"
		}
		ownerText := ""
		if owner["status"] == "verified" {
			ownerText = fmt.Sprintf("%s (PID %v)", text(owner["command"]), owner["pid"])
		} else if observed["claim"] != "inactive" {
			ownerText = "Unknown"
		}
		portText := "Unassigned"
		if port := observed["port"]; port != nil {
			status := map[string]string{"in_use": "TCP in use", "free": "no TCP listener", "unavailable": "TCP unverified", "not_checked": "TCP not checked"}[text(observation["status"])]
			portText = fmt.Sprintf("%v (%s)", port, status)
		} else if observation["reason"] != "assignment_missing" {
			portText = "Unresolved"
		}
		state := map[string]string{"controlled": "Controllable", "untracked": "Unregistered", "unmanaged": "Unmanaged listener", "unavailable": "Unverified", "available": "No active claim"}[text(observed["state"])]
		if observed["allocation"] != nil {
			state = "Port allocated elsewhere"
		}
		showListener = showListener || listenerText != ""
		showOwner = showOwner || ownerText != ""
		rows = append(rows, map[string]any{"command": observed["command"], "service": observed["service"], "port": portText, "listener": listenerText, "owner": ownerText, "control_label": state})
		if id := text(observed["execution_id"]); id != "" {
			seen[id] = true
		}
	}
	if len(rows) > 0 {
		columns := []ViewColumn{{"command", "Command", ""}, {"service", "Service", ""}, {"port", "Port", ""}}
		if showListener {
			columns = append(columns, ViewColumn{"listener", "TCP listener", "optional"})
		}
		if showOwner {
			columns = append(columns, ViewColumn{"owner", "Execution owner", "optional"})
		}
		columns = append(columns, ViewColumn{"control_label", "Control", ""})
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: columns, adaptive: true}, rows))
	}
	for _, value := range observations {
		observed, _ := value.(map[string]any)
		listener, _ := observed["listener"].(map[string]any)
		port, _ := observed["port_observation"].(map[string]any)
		if port["status"] == "in_use" && listener["status"] != "observed" {
			reason := map[string]string{"permission_denied": "Permission to inspect the listener was denied.", "deadline_exceeded": "Listener lookup timed out.", "listener_not_identified": "The OS did not identify the listener.", "observer_unavailable": "Listener lookup is unavailable.", "too_many_listeners": "Only the first 16 listener processes are shown."}[text(listener["reason"])]
			if reason == "" {
				reason = "Listener inspection is incomplete."
			}
			blocks = append(blocks, cliui.Paragraph(cliui.Literal(text(observed["service"])+": "+reason)))
		}
		if observed["owner_profile"] != nil && observed["owner_profile"] != data["profile"] || observed["owner_directory"] != nil && observed["owner_directory"] != data["directory"] {
			blocks = append(blocks, cliui.Paragraph(cliui.Literal(text(observed["service"])+" owner project: "+text(observed["owner_profile"])+" "+text(observed["owner_directory"]))))
		}
		if id := text(observed["execution_id"]); id != "" && observed["state"] != "controlled" {
			blocks = append(blocks, cliui.Fields(cliui.Field{Label: cliui.Literal("Execution"), Value: cliui.Literal(id)}))
		}
		if allocation, ok := observed["allocation"].(map[string]any); ok {
			blocks = append(blocks, cliui.Paragraph(cliui.Literal(text(observed["service"])+": Port allocation held by "+portAllocationDescription(allocation)+".")))
			continue
		}
		if observed["state"] == "controlled" || observed["state"] == "available" {
			continue
		}
		reason := controlReason(text(observed["reason"]))
		switch observed["reason"] {
		case "network_environment_required":
			reason = "Set the environment variable referenced by the fixed port, then check status again."
		case "invalid_config":
			reason = "Could not resolve the fixed port. Check the port declaration and its environment inputs."
		}
		if observed["state"] == "unmanaged" {
			reason = "No verified Devtools execution for this listener. Stop it through the tool that started it or select a different port."
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Literal(text(observed["service"])+": "+reason)))
	}
	var other []any
	for _, value := range items {
		item, _ := value.(map[string]any)
		if !seen[text(item["id"])] {
			other = append(other, value)
		}
	}
	if len(other) > 0 {
		blocks = append(blocks, cliui.Section(cliui.Literal("Tracked executions"), inventoryTable(inventoryLayout{columns: []ViewColumn{{"command", "Command", ""}, {"mode", "Mode", ""}, {"state", "State", "state"}, {"control.state", "Control", ""}, {"id", "Execution ID", ""}}}, other)))
	}
	compose := composeBlocks(data["docker"])
	blocks = append(blocks, compose...)
	if len(rows) == 0 && len(other) == 0 && len(interrupted) == 0 && len(compose) == 0 && data["complete"] != false {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("No active executions or assigned services.")))
	}
	diagnostics, _ := data["diagnostics"].([]any)
	for _, value := range diagnostics {
		diagnostic, _ := value.(map[string]any)
		code := text(diagnostic["code"])
		message := "Process inspection unavailable: " + strings.ReplaceAll(code, "_", " ") + "."
		if code == "migration_required" {
			message = "Process records require a storage upgrade. Port observations remain available."
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Literal(message)))
	}
	if actions, ok := actionBlocks(data["next_actions"]); ok {
		blocks = append(blocks, actions...)
	}
	return cliui.NewDocument(blocks...)
}
