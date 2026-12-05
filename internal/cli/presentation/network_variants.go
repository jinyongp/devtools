package presentation

import (
	"fmt"
	"sort"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
)

func proxyListView(data map[string]any, columns []ViewColumn, continuedPage, sortExplicit bool) cliui.Document {
	items, _ := data["items"].([]any)
	selection, _ := data["selection"].(map[string]any)
	scope, _ := selection["scope"].(map[string]any)
	page, _ := data["page"].(map[string]any)
	paginated := continuedPage || page["has_more"] == true
	indicator := proxyHostSortIndicator(selection)
	profile, directory := text(scope["profile"]), text(scope["directory"])
	heading := "Proxies"
	switch {
	case scope["global"] == true:
		heading = "Global proxies"
	case scope["all_profiles"] == true:
		heading = "All proxies"
	case profile != "":
		heading += " for " + profile
	}
	blocks := []cliui.Block{cliui.Heading(cliui.Literal(heading), 1)}
	var fields []cliui.Field
	if directory != "" {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Directory"), Value: cliui.Literal(directory)})
	}
	if scope["kind"] == "instance" && text(scope["instance_id"]) != "" {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Instance"), Value: cliui.Literal(text(scope["instance_id"]))})
	}
	if len(fields) > 0 {
		blocks = append(blocks, cliui.Fields(fields...))
	}
	if len(columns) > 0 {
		// Explicit selections keep the requested columns and the page's row order.
		columns = append([]ViewColumn(nil), columns...)
		for i := range columns {
			switch columns[i].Path {
			case "host":
				columns[i].Label += indicator
			case "profile":
				columns[i].Display = "proxy_profile"
			case "directory":
				columns[i].Display = "optional"
			case "status":
				columns[i].Display = "state"
			case "dns_issue":
				columns[i].Display = "proxy_dns_issue"
			}
		}
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: columns}, items))
		blocks = append(blocks, inventorySelectionNotes(data, true)...)
		return cliui.NewDocument(append(blocks, inventoryActionNotes(data)...)...)
	}

	var routes, missing, issues []any
	counts := map[string]int{}
	hasDirectory := false
	for _, item := range items {
		row, _ := item.(map[string]any)
		switch {
		case row["kind"] == "route":
			routes = append(routes, item)
			counts[text(row["status"])]++
			hasDirectory = hasDirectory || text(row["directory"]) != ""
		case row["status"] == "location_missing":
			missing = append(missing, item)
		default:
			issues = append(issues, item)
		}
	}
	if len(routes) > 0 {
		columns := []ViewColumn{{"host", "Host / Route" + indicator, "route"}, {"target_port", "Port", ""}, {"listener", "Listener", "listener"}, {"status", "State", "proxy_state"}}
		showProfile := profile == "" && scope["global"] != true
		showDirectory := directory == "" && hasDirectory
		if scope["all_profiles"] == true && !sortExplicit {
			blocks = append(blocks, groupedProxyRouteTables(columns, routes, showProfile, showDirectory)...)
		} else {
			if showProfile {
				columns = append(columns, ViewColumn{"profile", "Profile", "proxy_profile"})
			}
			if showDirectory {
				columns = append(columns, ViewColumn{"directory", "Directory", "optional"})
			}
			blocks = append(blocks, inventoryTable(inventoryLayout{columns: columns}, routes))
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Styled(proxyRouteSummary(len(routes), counts, paginated), cliui.Muted)))
	} else if paginated {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("No proxy routes on this page.")))
	} else {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("No proxy routes found.")))
	}
	locations := []ViewColumn{{"profile", "Profile", ""}, {"directory", "Directory", ""}}
	if len(missing) > 0 {
		blocks = append(blocks, cliui.Section(cliui.Literal(fmt.Sprintf("Missing locations (%d)", len(missing))),
			inventoryTable(inventoryLayout{columns: locations}, missing)))
	}
	if len(issues) > 0 {
		blocks = append(blocks, cliui.Section(cliui.Literal("Location issues"),
			inventoryTable(inventoryLayout{columns: append(locations, ViewColumn{"status", "State", "state"})}, issues)))
	}
	blocks = append(blocks, inventorySelectionNotes(data, true)...)
	return cliui.NewDocument(append(blocks, inventoryActionNotes(data)...)...)
}

func groupedProxyRouteTables(columns []ViewColumn, routes []any, showProfile, showDirectory bool) []cliui.Block {
	var projects, globals []any
	for _, route := range routes {
		if route.(map[string]any)["scope"] == "global" {
			globals = append(globals, route)
		} else {
			projects = append(projects, route)
		}
	}
	var blocks []cliui.Block
	if len(projects) > 0 {
		// The query already ordered the page by host. Keep that order within each profile.
		sort.SliceStable(projects, func(i, j int) bool {
			return text(projects[i].(map[string]any)["profile"]) < text(projects[j].(map[string]any)["profile"])
		})
		projectColumns := columns
		if showProfile {
			projectColumns = append([]ViewColumn{{"profile", "Profile ↑", "proxy_profile"}}, columns...)
		}
		if showDirectory {
			projectColumns = append(projectColumns, ViewColumn{"directory", "Directory", "optional"})
		}
		blocks = append(blocks, cliui.Section(cliui.Literal("Project proxies"), inventoryTable(inventoryLayout{columns: projectColumns}, projects)))
	}
	if len(globals) > 0 {
		blocks = append(blocks, cliui.Section(cliui.Literal("Global proxies"), inventoryTable(inventoryLayout{columns: columns}, globals)))
	}
	return blocks
}

func proxyHostSortIndicator(selection map[string]any) string {
	filters, _ := selection["filters"].(map[string]any)
	// The proxy list query calls its host sort field "name".
	if filters["sort"] == "name" {
		switch filters["order"] {
		case "asc":
			return " ↑"
		case "desc":
			return " ↓"
		}
	}
	return ""
}

func proxyRouteSummary(total int, counts map[string]int, paginated bool) string {
	summary := fmt.Sprintf("%d routes", total)
	if total == 1 {
		summary = "1 route"
	}
	if paginated {
		summary += " on this page"
	}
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
			return fmt.Sprintf("%s (%s).", summary, label)
		}
		states = append(states, fmt.Sprintf("%d %s", count, label))
		delete(counts, status)
	}
	return fmt.Sprintf("%s (%s).", summary, strings.Join(states, ", "))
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
		return cliui.NewDocument(outcomeHeading("No pending hosts operation."))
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
	blocks := []cliui.Block{outcomeHeading(message)}
	selection, _ := plan["selection"].(map[string]any)
	var rows []any
	var conditions []cliui.Block
	for _, key := range []string{"listeners", "routes", "exposures"} {
		items, _ := plan[key].([]any)
		for _, value := range items {
			item, _ := value.(map[string]any)
			listener, resource := text(item["listener"]), ""
			switch key {
			case "listeners":
				listener, resource = text(item["name"]), "Listener"
			case "routes":
				resource = "Route " + routeIdentity(item)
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
			rows = append(rows, map[string]any{"listener": listener, "resource": resource, "action": action})
		}
	}
	if owners, ok := plan["hosts_owners"].([]any); ok {
		for _, owner := range owners {
			rows = append(rows, map[string]any{"listener": "Hosts", "resource": text(owner), "action": action})
		}
	}
	if fingerprint := text(plan["ca_fingerprint"]); fingerprint != "" {
		if selection["remove_ca"] == true {
			rows = append(rows, map[string]any{"listener": "Shared", "resource": "CA " + fingerprint, "action": action})
			conditions = append(conditions, cliui.Paragraph(cliui.Words("Removing the shared CA also requires OS untrust.")))
		} else {
			conditions = append(conditions, cliui.Paragraph(cliui.Words("Shared CA removal is not selected.")))
		}
	}
	if len(rows) > 0 {
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: []ViewColumn{{"listener", "Listener", ""}, {"resource", "Resource", ""}, {"action", "Action", ""}}}, rows))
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
