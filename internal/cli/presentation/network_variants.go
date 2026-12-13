package presentation

import (
	"fmt"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
)

func proxyInventoryRows(items []any) ([]any, string, []cliui.Block) {
	var routes, missing, issues []any
	counts := map[string]int{}
	for _, item := range items {
		row, _ := item.(map[string]any)
		switch {
		case row["kind"] == "route":
			routes = append(routes, item)
			counts[text(row["status"])]++
		case row["status"] == "location_missing":
			missing = append(missing, item)
		default:
			issues = append(issues, item)
		}
	}
	var blocks []cliui.Block
	locations := []ViewColumn{{"profile", "Profile", ""}, {"directory", "Directory", ""}}
	if len(missing) > 0 {
		blocks = append(blocks, cliui.Section(cliui.Literal(fmt.Sprintf("Missing locations (%d)", len(missing))),
			inventoryTable(inventoryLayout{columns: locations}, missing)))
	}
	if len(issues) > 0 {
		blocks = append(blocks, cliui.Section(cliui.Literal("Location issues"),
			inventoryTable(inventoryLayout{columns: append(locations, ViewColumn{"status", "State", "state"})}, issues)))
	}
	return routes, proxyRouteStates(len(routes), counts), blocks
}

func proxyRouteStates(total int, counts map[string]int) string {
	var states []string
	for _, status := range append([]string{"ready", "activation_required", "alias_missing"}, keysInt(counts)...) {
		count := counts[status]
		if count == 0 {
			continue
		}
		label, _ := inventoryState(status)
		if status == "activation_required" && count > 1 {
			label = "Need activation"
		}
		label = strings.ToLower(label)
		if count == total {
			if status == "ready" && total > 1 {
				label = "all ready"
			}
			return label
		}
		states = append(states, fmt.Sprintf("%d %s", count, label))
		delete(counts, status)
	}
	return strings.Join(states, ", ")
}

func proxyDNSIssue(issue string) string {
	switch issue {
	case "hosts_mapping_missing":
		return "Hosts mapping missing"
	case "hosts_recovery_required":
		return "Hosts recovery pending"
	case "hosts_conflict":
		return "Conflicting hosts entries"
	case "hosts_unavailable":
		return "Hosts file unavailable"
	case "hosts_ownership_unknown":
		return "Hosts ownership unknown"
	case "dns_address_required":
		return "Loopback DNS address required"
	default:
		return "DNS issue (" + issue + ")"
	}
}

func hostsWriteMessage(effect any, replayed bool) string {
	if replayed {
		switch effect {
		case "performed":
			return "The saved request updated the OS hosts file."
		case "not_performed":
			return "The saved request needed no OS hosts write."
		default:
			return "The saved result could not confirm an OS hosts write."
		}
	}
	switch effect {
	case "performed":
		return "The OS hosts file was updated."
	case "not_performed":
		return "No OS hosts write was needed."
	default:
		return "The hosts step is recorded. The OS write could not be attributed to this invocation."
	}
}

func hostsChangeTable(rows []any, includeOwner bool) cliui.Block {
	columns := []ViewColumn{{"action", "Change", ""}, {"host", "Host", ""}, {"address", "Address", ""}}
	if includeOwner {
		columns = append(columns, ViewColumn{"owner", "Owner", ""})
	}
	return inventoryTable(inventoryLayout{columns: columns}, rows)
}

func hostsStatusView(data, item map[string]any) cliui.Document {
	if item["state"] == "none" {
		return cliui.NewDocument(append([]cliui.Block{outcomeHeading("No pending hosts operation.")}, inventoryActionNotes(data)...)...)
	}
	heading := "A hosts operation is pending."
	if item["pending"] == nil {
		heading = "The pending hosts operation could not be inspected."
	}
	blocks := []cliui.Block{outcomeHeading(heading)}
	ref, hasRoute := item["route_ref"].(map[string]any)
	if hasRoute {
		blocks = append(blocks, cliui.Fields(cliui.Field{Label: cliui.Literal("Route"), Value: cliui.Literal(routeIdentity(ref))}))
	}
	if item["state"] == "diverged" {
		blocks = append(blocks, cliui.Paragraph(cliui.Words("The OS hosts file changed since this operation was saved.")))
	}
	if item["recovery_action"] == "finalize" {
		blocks = append(blocks, cliui.Paragraph(cliui.Words("The hosts file already reflects the planned change. Finish recovery to record the result.")))
	}
	if rows, ok := item["file_changes"].([]any); ok {
		if len(rows) > 0 {
			blocks = append(blocks, hostsChangeTable(rows, false))
		} else {
			blocks = append(blocks, cliui.Paragraph(cliui.Literal("Recovery would normalize the Devtools-managed section of the hosts file.")))
		}
	} else if rows, ok := item["changes"].([]any); ok && len(rows) > 0 {
		blocks = append(blocks, hostsChangeTable(rows, !hasRoute))
	}
	if item["recovery_action"] == "blocked" {
		reason := map[string]string{
			"references_unavailable": "Restore access to the private hosts reference journal and check status again.",
			"hosts_unavailable":      "Check that the OS hosts file is readable and its writer has finished.",
			"ownership_unknown":      "Identify the owner of the managed hosts block before changing it.",
			"mapping_conflict":       "Compare the listed mappings with the conflicting entries in the OS hosts file.",
			"divergence_ambiguous":   "Compare the managed block with both the saved and planned mappings before changing it.",
			"isolated_write":         "This operation requires an OS hosts write, which is unavailable in this isolated store.",
			"helper_input_too_large": "The saved change exceeds the size supported by the OS hosts helper.",
		}[text(item["reason"])]
		if reason != "" {
			blocks = append(blocks, cliui.Paragraph(cliui.Literal(reason)))
		}
	}
	blocks = append(blocks, inventoryNotes(data)...)
	return cliui.NewDocument(blocks...)
}

func hostsPreviewView(data map[string]any) cliui.Document {
	blocks := []cliui.Block{outcomeHeading("Preview: Update hosts mappings.")}
	if rows, ok := data["file_changes"].([]any); ok {
		if len(rows) > 0 {
			blocks = append(blocks, hostsChangeTable(rows, false))
		} else {
			blocks = append(blocks, cliui.Paragraph(cliui.Literal("The Devtools-managed section of the hosts file would be normalized.")))
		}
	} else if mappings, ok := data["mappings"].([]any); ok && len(mappings) > 0 {
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: []ViewColumn{{"host", "Host", ""}, {"address", "Address", ""}}}, mappings))
	} else {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("No hosts mappings required.")))
	}
	if data["changed"] == false {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("The OS hosts file would stay the same.")))
	}
	blocks = append(blocks, selectedFields(data, "digest"), cliui.Paragraph(cliui.Literal("No files were changed.")))
	blocks = append(blocks, inventoryNotes(data)...)
	return cliui.NewDocument(blocks...)
}

func setupCheckView(item map[string]any) cliui.Document {
	boolLabel := func(value any) string {
		if flag, ok := value.(bool); ok {
			if flag {
				return "Enabled"
			}
			return "Disabled"
		}
		return "Unavailable"
	}
	mode := "Unrecognized: " + text(item["mode"])
	capability := boolLabel(item["enabled"])
	switch item["mode"] {
	case "native":
		mode, capability = "Native", "Not applicable"
	case "capability":
		mode = "Capability"
	}
	bind := "Unrecognized: " + text(item["bind_check"])
	if item["bind_check"] == "performed_when_listener_starts" {
		bind = "Checked when the listener starts"
	}
	blocks := []cliui.Block{cliui.Heading(cliui.Literal("Proxy setup check"), 1), cliui.Fields(
		cliui.Field{Label: cliui.Literal("Setup mode"), Value: cliui.Literal(mode)},
		cliui.Field{Label: cliui.Literal("Intent"), Value: cliui.Literal(boolLabel(item["intent_enabled"]))},
		cliui.Field{Label: cliui.Literal("Capability"), Value: cliui.Literal(capability)},
		cliui.Field{Label: cliui.Literal("Bind check"), Value: cliui.Literal(bind)},
	)}
	if item["recovery_required"] == true {
		blocks = append(blocks, cliui.Paragraph(cliui.Words("Setup recovery is required before its intent can be satisfied.")))
	}
	if item["executable_changed"] == true {
		blocks = append(blocks, cliui.Paragraph(cliui.Words("The executable changed since setup; its current capability must be reviewed.")))
	}
	return cliui.NewDocument(blocks...)
}

// teardownRouteState labels a resolved route's state, or why one is orphaned.
func teardownRouteState(status string) string {
	if label, ok := map[string]string{
		"route_undeclared": "Undeclared", "instance_missing": "Instance missing", "global_missing": "Route removed",
		"config_invalid": "Invalid configuration", "pinned": "Pinned", "unrecognized": "Unrecognized record",
	}[status]; ok {
		return label
	}
	label, _ := inventoryState(status)
	return label
}

func teardownView(data, plan map[string]any) cliui.Document {
	preview := data["dry_run"] == true
	message, action := "Removed selected proxy resources.", "Removed"
	if preview {
		message, action = "Preview: Remove proxy setup.", "Remove"
	}
	if !preview && data["changed"] == false {
		message, action = "No changes to proxy setup.", "No change"
	}
	if data["replayed"] == true {
		message, action = "Recorded proxy teardown result.", "Recorded removal"
	}
	// Routes stay declared; teardown only deactivates them.
	routeAction := map[string]string{"Remove": "Deactivate", "Removed": "Deactivated", "No change": "No change", "Recorded removal": "Recorded deactivation"}[action]
	details := map[string]map[string]any{}
	explained, _ := plan["route_details"].([]any)
	for _, value := range explained {
		detail, _ := value.(map[string]any)
		ref, _ := detail["route_ref"].(map[string]any)
		details[routeIdentity(ref)] = detail
	}
	blocks := []cliui.Block{outcomeHeading(message)}
	selection, _ := plan["selection"].(map[string]any)
	var rows []any
	var conditions []cliui.Block
	routes, orphaned := false, false
	for _, key := range []string{"listeners", "routes", "exposures"} {
		items, _ := plan[key].([]any)
		for _, value := range items {
			item, _ := value.(map[string]any)
			listener, resource, state, rowAction := text(item["listener"]), "", "—", action
			switch key {
			case "listeners":
				listener, resource = text(item["name"]), "Listener"
			case "routes":
				routes = true
				resource, rowAction = "Route "+routeIdentity(item), routeAction
				if detail := details[routeIdentity(item)]; detail != nil {
					listener = text(detail["effective_listener"])
					state = teardownRouteState(text(detail["status"]))
					if detail["reason"] == "activation_record" {
						state, orphaned = "Orphaned: "+state, true
					}
				}
			case "exposures":
				resource = "Exposure " + text(item["id"])
			}
			if listener == "" && selection["all"] != true {
				listener = text(selection["listener"])
				if listener == "" {
					listener = "default"
				}
			}
			if listener == "" {
				listener = "Unavailable"
			}
			rows = append(rows, map[string]any{"listener": listener, "resource": resource, "current": state, "action": rowAction})
		}
	}
	if owners, ok := plan["hosts_owners"].([]any); ok {
		for _, owner := range owners {
			rows = append(rows, map[string]any{"listener": "Hosts", "resource": text(owner), "current": "—", "action": action})
		}
	}
	if orphaned {
		conditions = append(conditions, cliui.Paragraph(cliui.Words("Orphaned routes no longer resolve from current declarations; only their activation records are deactivated.")))
	}
	if fingerprint := text(plan["ca_fingerprint"]); fingerprint != "" {
		if selection["remove_ca"] == true {
			rows = append(rows, map[string]any{"listener": "Shared", "resource": "CA " + fingerprint, "current": "—", "action": action})
			conditions = append(conditions, cliui.Paragraph(cliui.Words("Removing the shared CA also requires OS untrust.")))
		} else {
			conditions = append(conditions, cliui.Paragraph(cliui.Words("Shared CA removal is not selected.")))
		}
	}
	if len(rows) > 0 {
		columns := []ViewColumn{{"listener", "Listener", ""}, {"resource", "Resource", ""}}
		if routes {
			label := "State"
			if !preview {
				label = "Previous state"
			}
			columns = append(columns, ViewColumn{"current", label, ""})
		}
		columns = append(columns, ViewColumn{"action", "Action", ""})
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: columns}, rows))
	} else {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("No resources selected.")))
	}
	blocks = append(blocks, conditions...)
	if preview {
		blocks = append(blocks, selectedFields(plan, "digest"), cliui.Paragraph(cliui.Literal("No routes were changed.")))
	}
	if data["replayed"] == true {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("Saved result replayed.")))
	}
	blocks = append(blocks, inventoryNotes(data)...)
	return cliui.NewDocument(blocks...)
}
