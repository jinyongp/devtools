package presentation

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
	"github.com/jinyongp/devtools/internal/collectionquery"
)

type inventoryScope struct {
	profile, directory, instance string
	allProfiles, global          bool
}

func inventoryScopeFor(data, selection map[string]any) inventoryScope {
	selected, _ := selection["scope"].(map[string]any)
	scope := inventoryScope{
		profile: text(selected["profile"]), directory: text(selected["directory"]),
		global: selected["global"] == true,
	}
	if selected["kind"] == "instance" {
		scope.instance = text(selected["instance_id"])
	}
	scope.allProfiles = selected["all_profiles"] == true && scope.profile == "" && scope.directory == "" && scope.instance == ""
	if scope.profile == "" && !scope.allProfiles && !scope.global {
		scope.profile = text(data["profile"])
	}
	if scope.directory == "" && !scope.allProfiles && !scope.global {
		scope.directory = text(data["directory"])
	}
	return scope
}

func (s inventoryScope) title(base string) string {
	switch {
	case s.global:
		return "Global " + strings.ToLower(base)
	case s.allProfiles:
		return "All " + strings.ToLower(base)
	case s.profile != "":
		return base + " for " + s.profile
	default:
		return base
	}
}

func inventoryView(d Definition, data map[string]any, context DisplayContext) cliui.Document {
	items, _ := data["items"].([]any)
	selection, _ := data["selection"].(map[string]any)
	page, _ := data["page"].(map[string]any)
	paginated := context.ContinuedPage || page["has_more"] == true || text(data["next_cursor"]) != ""
	selected := inventoryScopeFor(data, selection)
	customColumns := len(context.Columns) != 0
	layout := inventoryLayoutFor(d, text(selection["view"]))
	unit, empty, stateSummary := "result", "No "+strings.ToLower(d.Title), ""
	var details []cliui.Block
	if customColumns {
		layout = inventoryLayout{columns: inventoryCustomColumns(context.Columns)}
		empty = "No items"
	} else {
		switch d.Command {
		case "proxy list":
			unit, empty = "route", "No proxy routes"
			if !paginated {
				empty += " found"
			}
			items, stateSummary, details = proxyInventoryRows(items)
		case "command list":
			unit, empty = "command", "No commands configured"
		case "port list":
			unit = "assignment"
		}
	}
	layout, sortField := inventorySort(layout, selection, context)
	blocks := []cliui.Block{cliui.Heading(cliui.Literal(selected.title(d.Title)), 1)}
	var fields []cliui.Field
	directoryInTable := layout.hasColumn("directory") && slices.ContainsFunc(items, func(item any) bool {
		return collectionquery.String(item, "directory") == selected.directory
	})
	if selected.directory != "" && !directoryInTable {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Directory"), Value: cliui.Literal(selected.directory)})
	}
	if selected.instance != "" {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Instance"), Value: cliui.Literal(selected.instance)})
	}
	if sortField != "" {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Sort"), Value: cliui.Literal(sortField)})
	}
	if len(fields) != 0 {
		blocks = append(blocks, cliui.Fields(fields...))
	}
	blocks = append(blocks, scope(data, map[string]bool{"profile": true, "directory": true})...)
	if len(items) != 0 {
		switch {
		case customColumns:
			blocks = append(blocks, inventoryTable(layout, items))
		case selected.allProfiles && !context.SortExplicit:
			blocks = append(blocks, inventoryScopeTables(d.Title, layout, selected, items)...)
		default:
			blocks = append(blocks, inventoryTable(inventoryScopeColumns(layout, selected, items, false), items))
		}
	}
	blocks = append(blocks, inventoryResultCount(len(items), unit, empty, stateSummary, paginated))
	blocks = append(blocks, details...)
	if d.Command == "bundle list" && text(data["revision"]) != "" {
		blocks = append(blocks, cliui.Fields(cliui.Field{Label: cliui.Literal("Revision"), Value: display(data["revision"])}))
	}
	blocks = append(blocks, inventorySelectionNotes(data, true)...)
	return cliui.NewDocument(append(blocks, inventoryActionNotes(data)...)...)
}

func inventoryResultCount(count int, unit, empty, stateSummary string, paginated bool) cliui.Block {
	message := empty
	if count > 0 {
		if count != 1 {
			unit += "s"
		}
		message = fmt.Sprintf("%d %s", count, unit)
	}
	if paginated {
		message += " on this page"
	}
	if stateSummary != "" {
		message += " (" + stateSummary + ")"
	}
	return cliui.Paragraph(cliui.Styled(message+".", cliui.Muted))
}

func inventorySort(layout inventoryLayout, selection map[string]any, context DisplayContext) (inventoryLayout, string) {
	filters, _ := selection["filters"].(map[string]any)
	name := text(filters["sort"])
	path, known := context.SortPaths[name]
	arrow := map[string]string{"asc": " ↑", "desc": " ↓"}[text(filters["order"])]
	if !known || arrow == "" {
		return layout, ""
	}
	for i, column := range layout.columns {
		if column.Path == path {
			layout.columns = slices.Clone(layout.columns)
			layout.columns[i].Label += arrow
			return layout, ""
		}
	}
	if context.SortExplicit {
		return layout, title(name) + arrow
	}
	return layout, ""
}

func inventoryCustomColumns(columns []ViewColumn) []ViewColumn {
	columns = slices.Clone(columns)
	for i, column := range columns {
		switch column.Path {
		case "profile":
			columns[i].Display = "scope_profile"
		case "directory":
			columns[i].Display = "optional"
		case "status":
			columns[i].Display = "state"
		case "dns_issue":
			columns[i].Display = "proxy_dns_issue"
		case "archive_state":
			columns[i].Display = "archive_state"
		}
	}
	return columns
}

func (l inventoryLayout) hasColumn(path string) bool {
	for _, column := range l.columns {
		if column.Path == path {
			return true
		}
	}
	return false
}

func inventoryRowProfile(row any) string {
	if profile := collectionquery.String(row, "profile"); profile != "" {
		return profile
	}
	return collectionquery.String(row, "route_ref.profile")
}

func inventoryRowIsGlobal(row any) bool {
	return collectionquery.String(row, "scope") == "global" || collectionquery.String(row, "route_ref.scope") == "global"
}

func inventoryScopeColumns(layout inventoryLayout, selected inventoryScope, items []any, grouped bool) inventoryLayout {
	if selected.global {
		return layout
	}
	hasProfile, hasDirectory := false, false
	for _, row := range items {
		hasProfile = hasProfile || inventoryRowProfile(row) != "" || inventoryRowIsGlobal(row)
		hasDirectory = hasDirectory || collectionquery.String(row, "directory") != ""
	}
	if hasProfile && selected.profile == "" && !layout.hasColumn("profile") {
		column := ViewColumn{"profile", "Profile", "scope_profile"}
		if grouped {
			column.Label += " ↑"
			layout.columns = append([]ViewColumn{column}, layout.columns...)
			layout.optional = slices.Clone(layout.optional)
			for i := range layout.optional {
				layout.optional[i]++
			}
		} else {
			layout.columns = append(slices.Clone(layout.columns), column)
		}
	}
	if hasDirectory && selected.directory == "" && !layout.hasColumn("directory") {
		layout.columns = append(slices.Clone(layout.columns), ViewColumn{"directory", "Directory", "optional"})
	}
	return layout
}

func inventoryScopeTables(title string, layout inventoryLayout, selected inventoryScope, items []any) []cliui.Block {
	var projects, globals []any
	for _, row := range items {
		if inventoryRowIsGlobal(row) {
			globals = append(globals, row)
		} else {
			projects = append(projects, row)
		}
	}
	var blocks []cliui.Block
	if len(projects) != 0 {
		// Group only the current page. Keep query order within each profile.
		sort.SliceStable(projects, func(i, j int) bool {
			return inventoryRowProfile(projects[i]) < inventoryRowProfile(projects[j])
		})
		projectLayout := inventoryScopeColumns(layout, selected, projects, true)
		blocks = append(blocks, cliui.Section(cliui.Literal("Project "+strings.ToLower(title)), inventoryTable(projectLayout, projects)))
	}
	if len(globals) != 0 {
		blocks = append(blocks, cliui.Section(cliui.Literal("Global "+strings.ToLower(title)), inventoryTable(layout, globals)))
	}
	return blocks
}
