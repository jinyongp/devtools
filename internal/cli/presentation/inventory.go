package presentation

import (
	"fmt"
	"sort"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
	"github.com/jinyongp/devtools/internal/collectionquery"
)

type inventoryLayout struct {
	columns  []ViewColumn
	optional []int
	adaptive bool
}

func inventoryLayoutFor(d Definition, view string) inventoryLayout {
	l := inventoryLayout{columns: d.Columns}
	switch d.Command {
	case "project status", "process list":
		l.columns = []ViewColumn{{"command", "Command", ""}, {"mode", "Mode", ""}, {"state", "State", "state"}, {"readiness", "Readiness", "readiness"}, {"id", "Execution ID", ""}}
		switch view {
		case "current":
			l.columns = []ViewColumn{{"command", "Command", ""}, {"mode", "Mode", ""}, {"current_state", "Current", "state"}, {"last_attempt", "Last attempt", "attempt"}, {"last_changed", "Last changed", ""}}
		case "history":
			l.columns = []ViewColumn{{"command", "Command", ""}, {"state", "State", "state"}, {"created_at", "Created", ""}, {"ended_at", "Ended", "ended"}, {"reason", "Reason", "reason"}, {"execution_id", "Execution ID", ""}}
		}
	case "variable list", "secret list":
		l.optional = []int{2}
	case "values list":
		l.optional = []int{3}
	case "bundle list":
		l.columns = []ViewColumn{{"name", "Bundle", ""}, {"value_ids", "Keys", "count"}, {"bundle_id", "Bundle ID", ""}}
		l.optional = []int{1}
	case "values uses":
		l.columns = append(l.columns, ViewColumn{"selection", "Bundle", ""})
	case "values execution list":
		l.columns = append(l.columns, ViewColumn{"expires_at", "Expires", ""})
	case "instance list":
		l.columns = []ViewColumn{{"alias", "Alias", "alias"}, {"location_status", "Location", "location"}, {"directory", "Directory", ""}, {"instance_id", "Instance ID", ""}}
		l.optional = []int{0}
	case "proxy logs":
		l.columns = append(l.columns, ViewColumn{"reason", "Reason", "reason"})
		l.optional = []int{3}
	case "expose list":
		l.columns = []ViewColumn{{"id", "Exposure ID", ""}, {"provider", "Provider", "optional"}, {"state", "State", ""}, {"reason", "Reason", "optional"}, {"url", "URL", "optional"}}
		l.optional = []int{3}
	}
	return l
}

func keysInt(values map[string]int) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
func text(value any) string { s, _ := value.(string); return s }
func plainCell(value cliui.Text) string {
	var b strings.Builder
	for _, span := range value.Spans {
		b.WriteString(span.Text)
	}
	return b.String()
}

func inventoryTable(layout inventoryLayout, items []any) cliui.Block {
	if len(items) == 0 {
		return cliui.Paragraph(cliui.Literal("No items."))
	}
	showCurrent := layout.hasColumn("current_state")
	if len(layout.columns) > 8 {
		// Explicit column selections can exceed the table's width contract.
		// Keep the same selected rows and fields in a stacked representation.
		blocks := make([]cliui.Block, 0, len(items))
		for index, item := range items {
			fields := make([]cliui.Field, 0, len(layout.columns))
			for _, column := range layout.columns {
				fields = append(fields, cliui.Field{Label: cliui.Literal(column.Label), Value: inventoryCell(item, column)})
			}
			row := []cliui.Block{cliui.Fields(fields...)}
			if showCurrent {
				row = append(row, processConflictDetails(item)...)
			}
			blocks = append(blocks, cliui.Section(cliui.Literal(fmt.Sprintf("Item %d", index+1)), row...))
		}
		return cliui.Section(cliui.Literal("Items"), blocks...)
	}
	columns := make([]cliui.Column, len(layout.columns))
	for i, c := range layout.columns {
		columns[i] = cliui.Column{Label: cliui.Literal(c.Label)}
	}
	rows := make([]cliui.Row, len(items))
	for i, item := range items {
		for _, c := range layout.columns {
			rows[i].Cells = append(rows[i].Cells, inventoryCell(item, c))
		}
		if showCurrent {
			rows[i].Details = processConflictDetails(item)
		}
	}
	if layout.adaptive {
		table, _ := cliui.Table(columns, rows)
		return table
	}
	table, _ := cliui.CompactTable(columns, rows, layout.optional...)
	return table
}

func processConflictDetails(item any) []cliui.Block {
	if collectionquery.Value(item, "current_state") != "conflict" {
		return nil
	}
	ids, _ := stringArray(collectionquery.Value(item, "active_execution_ids"))
	if len(ids) == 0 {
		return nil
	}
	return []cliui.Block{cliui.Fields(cliui.Field{Label: cliui.Literal("Execution IDs"), Value: cliui.Literal(strings.Join(ids, "\n"))})}
}

func inventoryCell(item any, column ViewColumn) cliui.Text {
	row, _ := item.(map[string]any)
	value := collectionquery.Value(item, column.Path)
	s := text(value)
	if column.Display == "" && (column.Path == "state" || column.Path == "completion_status" || column.Path == "execution_status" || column.Path == "execution_state" || column.Path == "delivery_state") {
		return domainState(value)
	}
	if column.Path == "env" && s == "" {
		return cliui.Literal("common")
	}
	if column.Path == "overrides" {
		if value == true {
			return cliui.Literal("Yes")
		}
		return cliui.Literal("No")
	}
	if column.Display == "onoff" {
		if value == true {
			return cliui.Literal("Present")
		}
		return cliui.Literal("Absent")
	}
	switch column.Display {
	case "scope_profile":
		if inventoryRowIsGlobal(item) {
			return cliui.Literal("Global")
		}
		s = inventoryRowProfile(item)
		fallthrough
	case "optional":
		if s == "" {
			return cliui.Literal("—")
		}
		return cliui.Literal(s)
	case "attempt":
		if attempt, ok := value.(map[string]any); ok {
			state, _ := inventoryState(text(attempt["state"]))
			label := state
			if action := text(attempt["action"]); action != "" {
				label = action + ": " + state
			}
			if reason := text(attempt["reason"]); reason != "" {
				label += " (" + reason + ")"
			}
			return cliui.Literal(label)
		}
		return cliui.Literal("Not attempted")
	case "argv":
		if argv, ok := stringArray(value); ok {
			return cliui.Literal(argvDisplay(argv))
		}
	case "command_exec":
		return commandInventoryExecution(row)
	case "archive_state":
		if s != "" {
			return cliui.Literal(title(s))
		}
		if row["purged_at"] != nil {
			return cliui.Literal("Purged")
		}
		if row["restored_at"] != nil {
			return cliui.Literal("Restored")
		}
		return cliui.Literal("Archived")
	case "ended":
		if value == nil {
			if row["state"] == "running" || row["state"] == "starting" || row["state"] == "stopping" {
				return cliui.Literal("Not ended")
			}
			return cliui.Literal("Not recorded")
		}
		return display(value)
	case "yesno":
		if value == true {
			return cliui.Literal("Yes")
		}
		return cliui.Literal("No")
	case "check_state":
		label, role := stateLabel(s)
		return cliui.Styled(label, role)
	case "summary":
		if object, ok := value.(map[string]any); ok {
			if summary := text(object["summary"]); summary != "" {
				return cliui.Literal(summary)
			}
			return cliui.Literal("Recorded event")
		}
	case "run":
		if object, ok := value.(map[string]any); ok {
			return display(object["run_id"])
		}
	case "result":
		if object, ok := value.(map[string]any); ok {
			if result := text(object["result"]); result != "" {
				label := "Recorded " + result
				if object["applicable_when_recorded"] == false {
					label += " (not applicable)"
				}
				return cliui.Literal(label)
			}
		}
		if value == nil || s == "" {
			if _, exists := row[column.Path]; !exists {
				return cliui.Styled("Unavailable", cliui.Warning)
			}
			return cliui.Literal("Not recorded")
		}
	case "count":
		if items, ok := value.([]any); ok {
			return cliui.Literal(fmt.Sprint(len(items)))
		}
	case "alias":
		if s == "" {
			s = "Unnamed"
		}
		return cliui.Literal(s)
	case "listener":
		if s == "" {
			s = "default"
		}
		return cliui.Literal(s)
	case "route":
		if s != "" {
			return cliui.Literal(s)
		}
		if name := text(row["proxy"]); name != "" {
			return cliui.Literal("route:" + name)
		}
		if id := text(row["route_id"]); id != "" {
			return cliui.Literal("route:" + id)
		}
		return cliui.Styled("Unavailable", cliui.Warning)
	case "proxy_state":
		if issue := text(row["dns_issue"]); issue != "" {
			return cliui.Styled(proxyDNSIssue(issue), cliui.Warning)
		}
		fallthrough
	case "state":
		label, role := inventoryState(s)
		return cliui.Styled(label, role)
	case "proxy_dns_issue":
		if s != "" {
			return cliui.Styled(proxyDNSIssue(s), cliui.Warning)
		}
		return cliui.Literal("—")
	case "location":
		label, ok := map[string]string{"available": "Available", "present": "Available", "missing": "Missing", "unknown": "Unverified"}[s]
		if !ok {
			label = "Unverified"
		}
		return cliui.Literal(label)
	case "readiness":
		if row["ready_configured"] == false {
			return cliui.Literal("Not configured")
		}
		if ready, ok := value.(map[string]any); ok {
			if ready["ready"] == true {
				return cliui.Styled("Ready", cliui.Success)
			}
			if ready["reason"] == "not_configured" {
				return cliui.Literal("Not configured")
			}
			return cliui.Styled("Not ready", cliui.Failure)
		}
		return cliui.Styled("Unverified", cliui.Warning)
	case "reason":
		if s == "" {
			return cliui.Literal("None")
		}
	}
	if value == nil {
		return cliui.Styled("Unavailable", cliui.Warning)
	}
	return display(value)
}

func domainState(value any) cliui.Text {
	label, role := domainStateLabel(value)
	return cliui.Styled(label, role)
}

func domainStateLabel(value any) (string, cliui.Role) {
	state := text(value)
	if state == "preparing" || state == "auth_required" || state == "stopping" {
		return inventoryState(state)
	}
	protection := map[string]string{"uninitialized": "Uninitialized", "locked": "Locked", "unlocked": "Unlocked", "locking": "Locking", "locked_manual": "Manually locked", "recovery_required": "Recovery required", "released": "Released", "revoked": "Revoked", "taken_over": "Taken over", "interrupted": "Interrupted"}
	if label, ok := protection[state]; ok {
		role := cliui.Primary
		if state == "locking" {
			role = cliui.Info
		}
		if state == "recovery_required" {
			role = cliui.Warning
		}
		return label, role
	}
	labels := map[string]string{"open": "Open", "done": "Done", "canceled": "Canceled", "active": "Active", "inactive": "Inactive", "draft": "Draft", "none": "None", "current": "Current", "stale": "Stale", "idle": "Idle", "blocked": "Blocked", "ready": "Ready", "running": "Running", "starting": "Starting", "stopped": "Stopped", "failed": "Failed", "unknown": "Unknown", "prepared": "Prepared", "approved": "Approved", "delivering": "Delivering", "delivered": "Delivered", "expired": "Expired", "not_started": "Not started", "unreported": "Unreported", "reported_started": "Reported started", "reported_finished": "Reported finished", "reported_failed": "Reported failed", "reported_unknown": "Reported unknown", "finished": "Finished", "completed": "Completed", "needs_work": "Needs work"}
	label, ok := labels[state]
	if !ok {
		if value == nil {
			return "Unavailable", cliui.Warning
		}
		return "Unrecognized: " + state, cliui.Warning
	}
	role := cliui.Primary
	switch state {
	case "unknown", "stale", "blocked", "expired", "needs_work":
		role = cliui.Warning
	case "failed", "reported_failed":
		role = cliui.Failure
	case "running", "starting", "delivering":
		role = cliui.Info
	}
	return label, role
}

func inventoryState(state string) (string, cliui.Role) {
	switch state {
	case "inactive":
		return "Inactive", cliui.Primary
	case "config_invalid":
		return "Invalid configuration", cliui.Warning
	case "listener_not_found":
		return "Listener missing", cliui.Warning
	case "preparing":
		return "Preparing", cliui.Info
	case "stopping":
		return "Stopping", cliui.Info
	case "active":
		return "Active", cliui.Info
	case "auth_required":
		return "Authentication required", cliui.Warning
	case "recovery_required":
		return "Recovery required", cliui.Warning
	}
	labels := map[string]string{"exited": "Exited", "not_started": "Not started", "conflict": "Conflicting runs", "ready": "Ready", "pass": "Ready", "fail": "Not ready", "not_ready": "Not ready", "running": "Running", "starting": "Starting", "stopped": "Stopped", "failed": "Failed", "interrupted": "Interrupted", "unknown": "Unknown", "unchanged": "Unchanged", "activation_required": "Needs activation", "alias_missing": "Alias missing", "location_missing": "Location missing", "assignment_missing": "No assignment", "host_conflict": "Host conflict", "config_unavailable": "Configuration unavailable", "instance_conflict": "Instance conflict", "host_invalid": "Invalid host", "disabled": "Disabled", "pending": "Pending", "expired": "Expired", "canceled": "Canceled"}
	label, ok := labels[state]
	if !ok {
		return "Unrecognized: " + state, cliui.Warning
	}
	role := cliui.Primary
	switch state {
	case "ready", "pass":
		role = cliui.Success
	case "failed", "fail", "not_ready":
		role = cliui.Failure
	case "running", "starting":
		role = cliui.Info
	case "conflict", "interrupted", "unknown", "activation_required", "alias_missing", "location_missing", "assignment_missing", "host_conflict", "config_unavailable", "instance_conflict", "host_invalid", "pending", "expired":
		role = cliui.Warning
	}
	return label, role
}

func inventoryNotes(data map[string]any) []cliui.Block {
	blocks := inventorySelectionNotes(data, false)
	if page, ok := data["page"].(map[string]any); ok {
		message := fmt.Sprintf("Showing %v results on this page.", page["count"])
		if page["has_more"] == true {
			message += " More results are available."
		}
		blocks = append(blocks, cliui.Paragraph(cliui.Styled(message, cliui.Muted)))
	}
	return append(blocks, inventoryActionNotes(data)...)
}

func inventorySelectionNotes(data map[string]any, compact bool) []cliui.Block {
	var blocks []cliui.Block
	if selection, ok := data["selection"].(map[string]any); ok {
		fields := []cliui.Field{}
		if view := text(selection["view"]); view != "" && (!compact || view != "current") {
			fields = append(fields, cliui.Field{Label: cliui.Literal("View"), Value: cliui.Literal(view)})
		}
		if chosen, ok := selection["scope"].(map[string]any); ok && !compact {
			for _, key := range []string{"kind", "profile", "directory", "instance_id"} {
				if value := text(chosen[key]); value != "" {
					fields = append(fields, cliui.Field{Label: cliui.Literal(title(key)), Value: cliui.Literal(value)})
				}
			}
		}
		if filters, ok := selection["filters"].(map[string]any); ok {
			for _, key := range []string{"query", "sort", "order", "time_field", "since", "until"} {
				if compact && (key == "sort" || key == "order" || key == "time_field" && text(filters["since"]) == "" && text(filters["until"]) == "") {
					continue
				}
				if value := text(filters[key]); value != "" {
					fields = append(fields, cliui.Field{Label: cliui.Literal(title(key)), Value: cliui.Literal(value)})
				}
			}
			if values, ok := filters["filters"].(map[string]any); ok {
				names := []string{}
				for key := range values {
					names = append(names, key)
				}
				sort.Strings(names)
				for _, key := range names {
					if v, ok := stringArray(values[key]); ok {
						label := title(key)
						if key == "env" {
							label = "Environment"
							for i, value := range v {
								if value == "" {
									v[i] = "common"
								}
							}
						}
						fields = append(fields, cliui.Field{Label: cliui.Literal(label), Value: cliui.Literal(strings.Join(v, ", "))})
					}
				}
			}
		}
		if len(fields) > 0 {
			blocks = append(blocks, cliui.Fields(fields...))
		}
	}
	return blocks
}

func (output *diagnosticOutput) addReportNotes(data map[string]any) {
	output.addActions(data["next_actions"])
	for _, key := range []string{"issues", "warnings", "unresolved", "pending"} {
		if rows, ok := data[key].([]any); ok {
			output.add(rows, false)
		}
	}
}

func inventoryActionNotes(data map[string]any) []cliui.Block {
	var output diagnosticOutput
	output.addReportNotes(data)
	blocks := output.finish()
	if cursor, ok := data["next_cursor"].(string); ok && cursor != "" {
		if actions, _ := data["next_actions"].([]any); len(actions) == 0 {
			blocks = append(blocks, cliui.Fields(cliui.Field{Label: cliui.Literal("Next cursor"), Value: cliui.Literal(cursor)}))
		}
	}
	return blocks
}
