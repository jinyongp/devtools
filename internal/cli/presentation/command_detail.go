package presentation

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
)

func commandProvenanceBlocks(entries []any) []cliui.Block {
	var rows []cliui.Row
	for _, value := range entries {
		entry, _ := value.(map[string]any)
		path, _ := stringArray(entry["path"])
		if len(path) == 0 {
			continue
		}
		sources, _ := entry["sources"].([]any)
		var descriptions []string
		for _, value := range sources {
			source, _ := value.(map[string]any)
			path, _ := stringArray(source["path"])
			label := title(text(source["kind"]))
			switch source["kind"] {
			case "config":
				label = "Config " + strings.Join(path, ".")
				if line := source["line"]; line != nil && fmt.Sprint(line) != "0" {
					label += " (line " + fmt.Sprint(line) + ")"
				}
			case "argv":
				label = "CLI --" + strings.Join(path, ".")
			}
			descriptions = append(descriptions, label)
		}
		rows = append(rows, cliui.Row{Cells: []cliui.Text{cliui.Literal(strings.Join(path, ".")), cliui.Words(strings.Join(descriptions, ", "))}})
	}
	if len(rows) == 0 {
		return nil
	}
	table, _ := cliui.Table([]cliui.Column{{Label: cliui.Literal("Field")}, {Label: cliui.Literal("Source")}}, rows)
	return []cliui.Block{cliui.Section(cliui.Literal("Provenance"), table)}
}

func commandRuntimeInputs(entries []any) []cliui.Block {
	var inputs []string
	var actions []any
	for _, value := range entries {
		entry, _ := value.(map[string]any)
		facts, _ := entry["facts"].(map[string]any)
		input := map[string]string{"bind": "bindings", "serve": "served routes", "values": "value inputs"}[text(facts["field"])]
		if input != "" && !slices.Contains(inputs, input) {
			inputs = append(inputs, input)
		}
		remedies, _ := entry["remedies"].([]any)
		actions = append(actions, remedies...)
	}
	var blocks []cliui.Block
	if len(inputs) > 0 {
		blocks = append(blocks, cliui.Paragraph(cliui.Words("Resolved during preflight: "+strings.Join(inputs, ", ")+".")))
	}
	if next, ok := actionBlocks(actions); ok {
		blocks = append(blocks, next...)
	}
	return blocks
}
