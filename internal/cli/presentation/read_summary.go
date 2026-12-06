package presentation

import (
	"fmt"

	"github.com/jinyongp/devtools/internal/cliui"
)

func portCheckView(data map[string]any) cliui.Document {
	item, _ := data["item"].(map[string]any)
	state, role := "Occupancy unverified", cliui.Warning
	switch item["occupancy"] {
	case "free":
		state, role = "Free", cliui.Success
	case "in_use":
		state = "In use"
	}
	name := fmt.Sprintf("Port %s (%v)", text(item["name"]), item["port"])
	blocks := []cliui.Block{stateHeading(name, state, role), selectedFields(item, "profile", "directory", "alias")}
	if reachable, ok := item["tcp_reachable"].(bool); ok {
		value := "No"
		if reachable {
			value = "Yes"
		}
		blocks = append(blocks, cliui.Fields(cliui.Field{Label: cliui.Literal("TCP reachable"), Value: cliui.Literal(value)}))
	}
	return cliui.NewDocument(blocks...)
}

func serviceSummaryView(d Definition, data map[string]any) (cliui.Document, bool) {
	item, _ := data["item"].(map[string]any)
	used := map[string]bool{}
	role := cliui.Primary
	var state string
	switch d.Command {
	case "backup status":
		if configured, known := item["configured"].(bool); known {
			state = "Not configured"
			if configured {
				state = "Configured"
			}
			used["configured"] = true
		}
	case "dashboard status":
		if running, known := item["running"].(bool); known {
			state = "Stopped"
			if running {
				state, role = "Running", cliui.Info
			}
			used["running"] = true
		}
	case "proxy ca status":
		if present, known := item["present"].(bool); known {
			state = "Not created"
			if present {
				state, role = "Trust unverified", cliui.Warning
				if data["trusted"] == true {
					state, role = "Trusted", cliui.Success
				} else if data["trusted"] == false {
					state = "Not trusted"
				}
			}
			used["present"] = true
		}
	case "vault status":
		if status := text(item["state"]); status != "" {
			state, role = domainStateLabel(status)
			used["state"] = true
		}
	}
	if state == "" {
		return cliui.Document{}, false
	}
	blocks := []cliui.Block{stateHeading(d.Title, state, role)}
	blocks = append(blocks, detailRemainder(item, used, "item", d)...)
	return cliui.NewDocument(append(blocks, inventoryActionNotes(data)...)...), true
}

func bindingsView(d Definition, data map[string]any) (cliui.Document, bool) {
	bindings, haveBindings := data["env"].(map[string]any)
	pending, havePending := data["pending"].([]any)
	if !haveBindings || !havePending {
		return cliui.Document{}, false
	}
	name := d.Title
	if d.Target != "" {
		name += " for " + d.Target
	}
	blocks := []cliui.Block{cliui.Heading(cliui.Literal(name), 1)}
	if len(pending) != 0 {
		var fields []cliui.Field
		for _, value := range pending {
			binding, _ := value.(map[string]any)
			key, code := text(binding["key"]), text(binding["code"])
			if key == "" || code == "" {
				return cliui.Document{}, false
			}
			reason := map[string]string{
				"assignment_missing": "No local port has been assigned.", "instance_not_found": "No local project instance has been registered.",
				"route_not_found": "The route is not configured for this scope.", "binding_conflict": "This name conflicts with a configured value.",
				"public_network_value_unavailable": "This value cannot be resolved from public network settings.",
			}[code]
			if reason == "" {
				reason = title(code) + "."
			}
			fields = append(fields, cliui.Field{Label: cliui.Literal(key), Value: cliui.Words(reason)})
		}
		blocks = append(blocks, cliui.Section(cliui.Literal("Pending bindings"), cliui.Fields(fields...)))
	}
	if d.Command == "proxy env" {
		endpoint, _ := data["item"].(map[string]any)
		var fields []cliui.Field
		if status := text(endpoint["status"]); status != "" {
			label, role := inventoryState(status)
			fields = append(fields, cliui.Field{Label: cliui.Literal("Route"), Value: cliui.Styled(label, role)})
		}
		if issue := proxyDNSIssue(text(endpoint["dns_issue"])); issue != "" {
			fields = append(fields, cliui.Field{Label: cliui.Literal("DNS"), Value: cliui.Words(issue)})
		}
		listener, _ := data["listener"].(map[string]any)
		if status := text(listener["state"]); status != "" {
			label, role := inventoryState(status)
			fields = append(fields, cliui.Field{Label: cliui.Literal("Listener"), Value: cliui.Styled(label, role)})
		}
		if ready, ok := data["upstream_ready"].(bool); ok && endpoint["port"] != nil && fmt.Sprint(endpoint["port"]) != "0" {
			label, role := "Not reachable", cliui.Warning
			if ready {
				label, role = "Reachable", cliui.Success
			}
			fields = append(fields, cliui.Field{Label: cliui.Literal("Upstream"), Value: cliui.Styled(label, role)})
		}
		blocks = append(blocks, cliui.Fields(fields...))
	}
	if len(bindings) == 0 {
		message := "No public bindings."
		if len(pending) != 0 {
			message = "No public bindings resolved."
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Literal(message)))
	} else {
		fields := make([]cliui.Field, 0, len(bindings))
		for _, key := range keys(bindings) {
			if _, ok := bindings[key].(string); !ok {
				return cliui.Document{}, false
			}
			fields = append(fields, cliui.Field{Label: cliui.Literal(key), Value: display(bindings[key])})
		}
		if len(pending) != 0 {
			blocks = append(blocks, cliui.Section(cliui.Literal("Resolved bindings"), cliui.Fields(fields...)))
		} else {
			blocks = append(blocks, cliui.Fields(fields...))
		}
	}
	if actions, valid := actionBlocks(data["next_actions"]); valid {
		blocks = append(blocks, actions...)
	}
	return cliui.NewDocument(blocks...), true
}

func maintenanceView(d Definition, data map[string]any) cliui.Document {
	message := "Retention pass finished."
	if data["dry_run"] == true {
		message = "Preview: Retention maintenance."
	}
	blocks := []cliui.Block{outcomeHeading(message)}
	if d.Target != "" {
		blocks = append(blocks, selectedFields(map[string]any{"profile": d.Target}, "profile"))
	}
	if data["verification_pending"] == true {
		blocks = append(blocks, cliui.Paragraph(cliui.Styled("Some artifacts still require verification.", cliui.Warning)))
	}
	fields := []cliui.Field{{Label: cliui.Literal("Artifacts examined"), Value: display(data["examined"])}}
	if data["dry_run"] != true {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Artifacts changed"), Value: display(data["changed"])},
			cliui.Field{Label: cliui.Literal("Bodies reclaimed"), Value: display(data["reclaimed_bodies"])})
	}
	blocks = append(blocks, cliui.Fields(fields...))
	items, _ := data["items"].([]any)
	var rows []any
	for _, value := range items {
		item, _ := value.(map[string]any)
		state := "Retained"
		if item["changed"] == true {
			state = "Changed"
		} else if item["eligible"] == true {
			state = "Eligible"
		}
		reason := ""
		if code := text(item["reason"]); code != "" {
			reason = title(code)
		}
		rows = append(rows, map[string]any{"kind": title(text(item["kind"])), "id": item["id"], "result": state, "reason": reason})
	}
	if len(rows) > 0 {
		blocks = append(blocks, inventoryTable(inventoryLayout{adaptive: true, columns: []ViewColumn{
			{"kind", "Artifact", ""}, {"id", "ID", ""}, {"result", "Result", ""}, {"reason", "Reason", "optional"},
		}}, rows))
	}
	if data["has_more"] == true {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("More artifacts remain to be examined.")))
	}
	return cliui.NewDocument(blocks...)
}
