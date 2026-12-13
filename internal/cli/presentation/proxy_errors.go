package presentation

import (
	"fmt"

	"github.com/jinyongp/devtools/internal/cliui"
)

// proxyErrorsView puts the blocked routes and the next step before the
// recorded aggregates.
func proxyErrorsView(data map[string]any) cliui.Document {
	if data["available"] != true {
		blocks := []cliui.Block{stateHeading("Proxy errors", "Diagnostics unavailable", cliui.Warning)}
		return cliui.NewDocument(append(blocks, inventoryActionNotes(data)...)...)
	}
	items, _ := data["items"].([]any)
	blocked := map[string]bool{}
	var rows []any
	for _, value := range items {
		item, _ := value.(map[string]any)
		route := text(item["host"])
		if route == "" {
			route = text(item["route"])
		}
		if item["failure"] == true {
			blocked[fmt.Sprintf("%s:%v", text(item["route"]), item["port"])] = true
		}
		rows = append(rows, map[string]any{"host": route, "port": item["port"], "cause": upstreamCause(item), "count": item["count"], "last_seen": item["last_seen"], "listener": item["listener"]})
	}
	heading := outcomeHeading("No proxy failures recorded.")
	if other := data["other_listener_failures"]; other != nil && fmt.Sprint(other) != "0" {
		heading = outcomeHeading("No proxy failures recorded on this listener.")
	}
	if len(blocked) == 1 {
		heading = stateHeading("Proxy errors", "1 route had failed requests", cliui.Failure)
	} else if len(blocked) > 1 {
		heading = stateHeading("Proxy errors", fmt.Sprintf("%d routes had failed requests", len(blocked)), cliui.Failure)
	}
	blocks := append([]cliui.Block{heading}, inventoryActionNotes(data)...)
	if len(rows) > 0 {
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: []ViewColumn{{"host", "Route", ""}, {"cause", "Cause", ""}, {"count", "Count", ""}, {"last_seen", "Last seen", ""}, {"port", "Port", ""}, {"listener", "Listener", "optional"}}, optional: []int{5}}, rows))
	}
	window := fmt.Sprintf("Recorded by the proxy started %s; updated %s.", text(data["started_at"]), text(data["written_at"]))
	blocks = append(blocks, cliui.Paragraph(cliui.Styled(window, cliui.Muted)))
	if dropped := fmt.Sprint(data["dropped"]); data["dropped"] != nil && dropped != "0" {
		blocks = append(blocks, cliui.Paragraph(cliui.Words(dropped+" events are not listed because of the size limit.")))
	}
	return cliui.NewDocument(blocks...)
}

func upstreamCause(item map[string]any) string {
	switch category := text(item["category"]); category {
	case "backend_status":
		return fmt.Sprintf("Server returned %v", item["status"])
	case "unexpected_eof":
		return "Unexpected EOF"
	case "connect_retried":
		return "Waited for server"
	case "ipv6_only_backend":
		return "Connected over ::1"
	default:
		return title(category)
	}
}
