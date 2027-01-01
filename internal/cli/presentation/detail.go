package presentation

import (
	"fmt"
	"sort"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
)

func detailLocationScope(command string) bool {
	for _, prefix := range []string{"command ", "project ", "process ", "port ", "instance "} {
		if strings.HasPrefix(command, prefix) {
			return true
		}
	}
	return false
}

func detailFieldOrder(d Definition, prefix string) []string {
	fields := detailFieldMembership[d.Command][prefix]
	priority := "command name key exec mode state control cleanup status completion_status execution_status ready_configured readiness previous_id id instance_id profile directory env selection inject serve bind requirements ready output provenance config_path unresolved source integrity_verified runner_id execution_id input_id approval delivery_state execution_state expires_at exit_code result reason"
	switch {
	case d.Command == "command explain" && prefix == "":
		priority = "unresolved config_path provenance revision"
	case d.Command == "config inspect" && prefix == "":
		priority = "config_path format revision document"
	case strings.HasPrefix(d.Command, "vault "):
		priority = "state backend idle_expires_at rewrap"
	case strings.HasPrefix(d.Command, "proxy ") || strings.HasPrefix(d.Command, "expose "):
		priority = "host route_ref listener url route_url port origin_port serve_port state status provider reason auth client_setup trusted present fingerprint not_after"
	case strings.HasPrefix(d.Command, "backup ") || strings.HasPrefix(d.Command, "profile "):
		priority = "profile configured directory created_at profiles values tasks envs variables secrets instances processes task_counts active_process_count"
	case strings.HasPrefix(d.Command, "values "):
		priority = "selection integrity_verified values runner_id runner_instance_id instance_id execution_id external_execution_id input_id delivery_id delivery_state execution_state expires_at revision result exit_code reason external_ref fact_source reporter_instance_id enabled protocol redaction_protocol"
	}
	positions := map[string]int{}
	for i, key := range strings.Fields(priority) {
		positions[key] = i + 1
	}
	keys := strings.Fields(fields)
	sort.SliceStable(keys, func(i, j int) bool {
		a, b := positions[keys[i]], positions[keys[j]]
		if a == 0 {
			a = len(positions) + 1
		}
		if b == 0 {
			b = len(positions) + 1
		}
		if a != b {
			return a < b
		}
		return keys[i] < keys[j]
	})
	return keys
}

func detailRemainder(data map[string]any, consumed map[string]bool, prefix string, d Definition) []cliui.Block {
	var blocks []cliui.Block
	var fields []cliui.Field
	flush := func() {
		if len(fields) > 0 {
			blocks = append(blocks, cliui.Fields(fields...))
			fields = nil
		}
	}
	for _, key := range detailFieldOrder(d, prefix) {
		value, exists := data[key]
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		if !exists || consumed[key] || value == nil || value == "" || omit(path, value, d) {
			continue
		}
		if key == "vault_id" || key == "generation" {
			continue
		}
		if prefix == "item" && (key == "profile" || key == "directory" && detailLocationScope(d.Command) || key == "env" || key == "selection") {
			continue
		}
		label := title(key)
		if key == "exec" {
			if argv, ok := stringArray(value); ok {
				fields = append(fields, cliui.Field{Label: cliui.Literal("Exec"), Value: cliui.Styled(argvDisplay(argv), cliui.Muted)})
			}
			continue
		}
		if scalar(value) {
			displayed := display(value)
			switch key {
			case "state", "delivery_state", "execution_state":
				displayed = domainState(value)
			case "tasks", "values":
				if present, ok := value.(bool); ok {
					displayed = cliui.Literal("Absent")
					if present {
						displayed = cliui.Literal("Present")
					}
				}
			}
			fields = append(fields, cliui.Field{Label: cliui.Literal(label), Value: displayed})
			continue
		}
		if array, ok := value.([]any); ok && d.Command == "command explain" && prefix == "" {
			switch key {
			case "provenance":
				flush()
				blocks = append(blocks, commandProvenanceBlocks(array)...)
				continue
			case "unresolved":
				flush()
				blocks = append(blocks, commandRuntimeInputs(array)...)
				continue
			}
		}
		if array, ok := value.([]any); ok && len(array) == 0 {
			continue
		}
		if object, ok := value.(map[string]any); ok {
			if key == "requirements" || key == "output" || key == "readiness" || key == "control" || key == "cleanup" {
				allowed := strings.Fields(map[string]string{"requirements": "tools vars secs", "output": "mode stdout stderr", "readiness": "ready reason exit_code", "control": "state reason stop restart check", "cleanup": "scope state reason"}[key])
				filtered := map[string]any{}
				for _, name := range allowed {
					if value, ok := object[name]; ok && (key != "output" || value != "") {
						filtered[name] = value
					}
				}
				object = filtered
				value = filtered
			}
			if len(object) == 0 {
				continue
			}
		}
		flush()
		sectionLabel := map[string]string{"serve": "Services", "bind": "Bindings", "ready": "Readiness", "output": "Output policy", "run_on": "Runs on", "inputs": "Inputs", "outputs": "Outputs", "provenance": "Provenance", "unresolved": "Unresolved", "document": "Declared configuration"}[key]
		if sectionLabel == "" {
			sectionLabel = title(key)
		}
		if key == "result" {
			blocks = append(blocks, named(sectionLabel, value)...)
		} else {
			blocks = append(blocks, cliui.Section(cliui.Literal(sectionLabel), detailTree(value)...))
		}
	}
	flush()
	return blocks
}

// Details that are explicitly requested keep their names and values. Group
// nested records without reintroducing the wire-format tree into common views.
func detailTree(value any) []cliui.Block {
	switch node := value.(type) {
	case map[string]any:
		var fields []cliui.Field
		var sections []cliui.Block
		for _, key := range keys(node) {
			item := node[key]
			if argv, valid := stringArray(item); key == "exec" && valid && len(argv) != 0 {
				fields = append(fields, cliui.Field{Label: cliui.Literal(key), Value: cliui.Literal(argvDisplay(argv))})
				continue
			}
			object, _ := item.(map[string]any)
			array, _ := item.([]any)
			if len(object)+len(array) == 0 {
				fields = append(fields, cliui.Field{Label: cliui.Literal(key), Value: display(item)})
			} else {
				sections = append(sections, cliui.Section(cliui.Literal(key), detailTree(item)...))
			}
		}
		return append([]cliui.Block{cliui.Fields(fields...)}, sections...)
	case []any:
		blocks := make([]cliui.Block, 0, len(node))
		for i, item := range node {
			if scalar(item) {
				blocks = append(blocks, cliui.Paragraph(display(item)))
				continue
			}
			if row, ok := item.(map[string]any); ok {
				label, rest := detailRow(row, i+1)
				blocks = append(blocks, cliui.Section(cliui.Literal(label), detailTree(rest)...))
				continue
			}
			blocks = append(blocks, cliui.Section(cliui.Literal(fmt.Sprintf("Entry %d", i+1)), detailTree(item)...))
		}
		return blocks
	default:
		return []cliui.Block{cliui.Paragraph(display(value))}
	}
}

func detailRow(row map[string]any, position int) (string, map[string]any) {
	for _, key := range []string{"key", "name", "title", "id", "instance_id", "directory"} {
		if label := text(row[key]); label != "" {
			rest := make(map[string]any, len(row)-1)
			for field, value := range row {
				if field != key {
					rest[field] = value
				}
			}
			return label, rest
		}
	}
	return fmt.Sprintf("Entry %d", position), row
}
