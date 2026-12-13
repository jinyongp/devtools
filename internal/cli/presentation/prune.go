package presentation

import (
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
)

var pruneReasons = map[string]string{
	"current": "Still declared", "listener_superseded": "Listener changed", "listener_missing": "Listener removed",
	"route_inactive": "Turned off", "route_undeclared": "Not declared", "instance_missing": "Instance removed",
	"global_missing": "Route removed", "location_missing": "Directory not found", "config_unavailable": "Configuration unreadable",
	"config_invalid": "Configuration invalid", "pinned": "Shared by an exposure", "unrecognized": "Unrecognized record",
	"not_found": "No stored record",
}

// pruneRecord names a record by profile and proxy, falling back to its key.
func pruneRecord(item map[string]any) string {
	ref, _ := item["route_ref"].(map[string]any)
	if ref["scope"] == "project" && text(item["profile_name"]) != "" {
		return text(item["profile_name"]) + "/" + text(ref["proxy"])
	}
	return text(item["key"])
}

func pruneView(data, plan map[string]any) cliui.Document {
	preview := data["dry_run"] == true
	message, action := "Removed orphaned proxy records.", "Removed"
	if preview {
		message, action = "Preview: Prune orphaned proxy records.", "Remove"
	}
	if !preview && data["changed"] == false {
		message, action = "No proxy records changed.", "No change"
	}
	if data["replayed"] == true {
		message, action = "Recorded proxy prune result.", "Recorded removal"
	}
	var rows, left []any
	var remedies []any
	for _, key := range []string{"hosts_owners", "activations"} {
		items, _ := plan[key].([]any)
		for _, value := range items {
			item, _ := value.(map[string]any)
			resource := "Activation record"
			if key == "hosts_owners" {
				hosts, _ := stringArray(item["hosts"])
				resource = "Hosts " + strings.Join(hosts, ", ")
			}
			rows = append(rows, map[string]any{"record": pruneRecord(item), "resource": resource, "reason": pruneReasons[text(item["status"])], "directory": text(item["directory"]), "action": action})
		}
	}
	excluded, _ := plan["excluded"].([]any)
	for _, value := range excluded {
		item, _ := value.(map[string]any)
		left = append(left, map[string]any{"record": pruneRecord(item), "reason": pruneReasons[text(item["status"])], "directory": text(item["directory"])})
		actions, _ := item["remedies"].([]any)
		remedies = append(remedies, actions...)
	}
	blocks := []cliui.Block{outcomeHeading(message)}
	if len(rows) > 0 {
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: []ViewColumn{{"record", "Route", ""}, {"resource", "Record", ""}, {"reason", "Reason", ""}, {"directory", "Directory", ""}, {"action", "Action", ""}}}, rows))
	} else {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("No records selected.")))
	}
	if len(left) > 0 {
		blocks = append(blocks, cliui.Paragraph(cliui.Words("Left in place:")),
			inventoryTable(inventoryLayout{columns: []ViewColumn{{"record", "Route", ""}, {"reason", "Reason", ""}, {"directory", "Directory", ""}}}, left))
		if actions, ok := actionBlocks(remedies); ok {
			blocks = append(blocks, actions...)
		}
	}
	if preview && len(rows) > 0 {
		blocks = append(blocks,
			cliui.Paragraph(cliui.Words("Declarations are not changed. A route declared again starts without its removed records: a default .localhost route can serve at once, others need proxy up.")),
			selectedFields(plan, "digest"), cliui.Paragraph(cliui.Literal("Nothing was changed.")))
	}
	if data["replayed"] == true {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("Saved result replayed.")))
	}
	blocks = append(blocks, inventoryNotes(data)...)
	return cliui.NewDocument(blocks...)
}
