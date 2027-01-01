package presentation

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/jinyongp/devtools/internal/cliui"
)

// Definition records why a field may be summarized or omitted. Unknown fields
// never enter an implicit omission rule, including fields added inside a row.
type Definition struct {
	Command             string
	Target, Destination string
	MembersKnown        bool
	MemberNames         []string
	Family              string
	Title               string
	Required            []Requirement
	Optional            []string
	KnownOmitted        []Omission
	Columns             []ViewColumn
}
type Requirement struct{ Path, Type string }
type Omission struct{ Path, Rule string }
type ViewColumn struct{ Path, Label, Display string }

var readViews = map[string]Definition{
	"remote check":         {Family: "list", Title: "Hosts", Required: []Requirement{{"items", "array"}, {"items.*.name", "string"}, {"items.*.host_env", "string"}, {"items.*.state", "string"}}},
	"process request show": {Family: "detail", Title: "Saved process request", Required: []Requirement{{"item", "object"}, {"item.state", "string"}, {"item.request_id", "string"}}},
	"project request show": {Family: "detail", Title: "Saved project request", Required: []Requirement{{"item", "object"}, {"item.state", "string"}, {"item.request_id", "string"}}},
	"version":              {Family: "detail", Title: "Version", Required: []Requirement{{"version", "string"}, {"commit", "string"}, {"protocol_version", "number"}}},
	"command list": {
		Family: "list", Title: "Commands",
		Required:     []Requirement{{"profile", "string"}, {"items", "array"}, {"items.*.name", "string"}, {"items.*.exec", "strings"}, {"items.*.inject", "boolean"}, {"items.*.env", "string"}, {"items.*.serve", "strings"}},
		Columns:      []ViewColumn{{"name", "Command", ""}, {"exec", "Exec", "command_exec"}},
		Optional:     []string{"items.*.selection", "items.*.values_update", "items.*.output", "items.*.mode", "items.*.compose", "items.*.run_on"},
		KnownOmitted: []Omission{{"items.*.serve", "empty-array"}, {"items.*.values_update", "notify"}, {"items.*.output", "default-output"}, {"items.*.mode", "host"}, {"items.*.compose", "null"}, {"items.*.run_on", "local"}},
	},
	"command inspect": {
		Family: "command", Title: "Command",
		Required:     []Requirement{{"profile", "string"}, {"item", "object"}, {"item.name", "string"}, {"item.exec", "strings"}, {"item.env", "string"}, {"item.inject", "boolean"}},
		Optional:     []string{"values", "item.selection", "item.serve", "item.bind", "item.requirements", "item.ready", "item.output", "item.values_update", "item.mode", "item.compose", "item.run_on", "item.inputs", "item.outputs"},
		KnownOmitted: []Omission{{"item.serve", "empty-array"}, {"item.bind", "empty-object"}, {"item.ready", "null"}, {"item.requirements", "empty-requirements"}, {"item.values_update", "notify"}, {"item.output", "default-output"}, {"item.mode", "host"}, {"item.compose", "null"}, {"item.run_on", "local"}, {"item.inputs", "empty-array"}, {"item.outputs", "empty-array"}},
	},
	"command explain": {Family: "detail", Title: "Command execution", Required: []Requirement{{"", "object"}},
		KnownOmitted: []Omission{{"item.requirements", "empty-requirements"}, {"item.output", "default-output"}, {"item.values_update", "notify"}, {"item.run_on", "local"}}},
	"command env":             {Family: "detail", Title: "Command bindings", Required: []Requirement{{"env", "object"}, {"env_keys", "strings"}, {"pending", "array"}}},
	"config inspect":          {Family: "detail", Title: "Configuration", Required: []Requirement{{"", "object"}}},
	"project inspect":         {Family: "detail", Title: "Project", Required: []Requirement{{"item", "object"}, {"paths", "object"}}},
	"project status":          {Family: "list", Title: "Project processes", Required: []Requirement{{"profile", "string"}, {"directory", "string"}, {"items", "array"}, {"items.*.id", "string"}, {"items.*.command", "string"}, {"items.*.state", "string"}}, Columns: []ViewColumn{{"command", "Command", ""}, {"state", "State", ""}, {"id", "Execution ID", ""}}},
	"project logs":            {Family: "log", Title: "Project logs", Required: []Requirement{{"id", "string"}, {"command", "string"}, {"content", "string"}}},
	"variable list":           {Family: "list", Title: "Variables", Required: []Requirement{{"profile", "string"}, {"items", "array"}, {"items.*.key", "string"}, {"items.*.source", "string"}, {"items.*.overrides", "boolean"}}, Columns: []ViewColumn{{"key", "Key", ""}, {"source", "Source", ""}, {"overrides", "Overrides", ""}}},
	"secret list":             {Family: "list", Title: "Secrets", Required: []Requirement{{"profile", "string"}, {"items", "array"}, {"items.*.key", "string"}, {"items.*.source", "string"}, {"items.*.overrides", "boolean"}}, Columns: []ViewColumn{{"key", "Key", ""}, {"source", "Source", ""}, {"overrides", "Overrides", ""}}},
	"variable get":            {Family: "value", Title: "Variable", Required: []Requirement{{"profile", "string"}, {"value", "string"}, {"metadata", "object"}, {"integrity_verified", "boolean"}}},
	"env list":                {Family: "list", Title: "Environments", Required: []Requirement{{"profile", "string"}, {"items", "strings"}}, Columns: []ViewColumn{{"", "Environment", ""}}},
	"bundle list":             {Family: "list", Title: "Bundles", Required: []Requirement{{"profile", "string"}, {"revision", "string"}, {"items", "array"}, {"items.*.name", "string"}, {"items.*.bundle_id", "string"}}, Columns: []ViewColumn{{"name", "Bundle", ""}, {"bundle_id", "Bundle ID", ""}}},
	"values list":             {Family: "list", Title: "Values", Required: []Requirement{{"profile", "string"}, {"items", "array"}, {"items.*.key", "string"}, {"items.*.kind", "string"}, {"items.*.source", "string"}, {"items.*.overrides", "boolean"}}, Columns: []ViewColumn{{"kind", "Kind", ""}, {"key", "Key", ""}, {"source", "Source", ""}, {"overrides", "Overrides", ""}}},
	"values inspect":          {Family: "detail", Title: "Value inputs", Required: []Requirement{{"profile", "string"}, {"env", "string"}, {"selection", "string"}, {"values", "object"}, {"values.state", "string"}}},
	"values status":           {Family: "detail", Title: "Value sync", Required: []Requirement{{"profile", "string"}, {"complete", "boolean"}, {"items", "array"}}},
	"values revision":         {Family: "detail", Title: "Value revision", Required: []Requirement{{"profile", "string"}, {"env", "string"}, {"revision", "string"}, {"integrity_verified", "boolean"}}},
	"values uses":             {Family: "list", Title: "Value uses", Required: []Requirement{{"profile", "string"}, {"items", "array"}, {"items.*.kind", "string"}, {"items.*.command", "string"}, {"items.*.env", "string"}}, Columns: []ViewColumn{{"command", "Command", ""}, {"kind", "Kind", ""}, {"env", "Environment", ""}}},
	"values request show":     {Family: "detail", Title: "Saved value request", Required: []Requirement{{"profile", "string"}, {"item", "object"}}},
	"values execution status": {Family: "detail", Title: "Value execution", Required: []Requirement{{"profile", "string"}, {"item", "object"}}},
	"values execution list":   {Family: "list", Title: "Value executions", Required: []Requirement{{"profile", "string"}, {"items", "array"}, {"items.*.execution_id", "string"}, {"items.*.delivery_state", "string"}, {"items.*.execution_state", "string"}}, Columns: []ViewColumn{{"execution_id", "Execution ID", ""}, {"delivery_state", "Delivery", ""}, {"execution_state", "Execution", ""}}},
	"values runner show":      {Family: "detail", Title: "Value runner", Required: []Requirement{{"profile", "string"}, {"item", "object"}}},
	"vault status":            {Family: "detail", Title: "Vault", Required: []Requirement{{"item", "object"}}},
	"profile list":            {Family: "list", Title: "Profiles", Required: []Requirement{{"items", "array"}, {"items.*.profile", "string"}, {"items.*.values", "boolean"}, {"items.*.tasks", "boolean"}}, Columns: []ViewColumn{{"profile", "Profile", ""}, {"values", "Values", "onoff"}, {"tasks", "Tasks", "onoff"}}},
	"profile inspect":         {Family: "detail", Title: "Profile", Required: []Requirement{{"item", "object"}}},
	"profile rename":          {Family: "mutation", Title: "Profile name", Required: []Requirement{{"profile", "string"}, {"changed", "boolean"}}},
	"instance list":           {Family: "list", Title: "Instances", Required: []Requirement{{"items", "array"}, {"items.*.instance_id", "string"}, {"items.*.profile", "string"}, {"items.*.directory", "string"}, {"items.*.location_status", "string"}}, Columns: []ViewColumn{{"profile", "Profile", ""}, {"location_status", "Location", ""}, {"directory", "Directory", ""}, {"instance_id", "Instance ID", ""}}},
	"instance show":           {Family: "detail", Title: "Instance", Required: []Requirement{{"item", "object"}}},
	"port list":               {Family: "list", Title: "Port assignments", Required: []Requirement{{"items", "array"}, {"items.*.name", "string"}, {"items.*.port", "number"}, {"items.*.profile", "string"}, {"items.*.instance_id", "string"}}, Columns: []ViewColumn{{"name", "Name", ""}, {"port", "Port", ""}}},
	"port show":               {Family: "detail", Title: "Port", Required: []Requirement{{"item", "object"}}},
	"proxy list":              {Family: "list", Title: "Proxies", Required: []Requirement{{"items", "array"}, {"items.*.kind", "string"}, {"items.*.status", "string"}}, Columns: []ViewColumn{{"host", "Host / Route", "route"}, {"target_port", "Port", ""}, {"listener", "Listener", "listener"}, {"status", "State", "proxy_state"}}},
	"proxy status":            {Family: "detail", Title: "Proxy status", Required: []Requirement{{"", "object"}}},
	"proxy hosts status":      {Family: "detail", Title: "Hosts recovery", Required: []Requirement{{"item", "object"}}},
	"proxy env":               {Family: "detail", Title: "Proxy environment", Required: []Requirement{{"", "object"}}},
	"proxy logs":              {Family: "list", Title: "Proxy events", Required: []Requirement{{"items", "array"}, {"items.*.time", "string"}, {"items.*.listener", "string"}, {"items.*.state", "string"}}, Columns: []ViewColumn{{"time", "Time", ""}, {"listener", "Listener", ""}, {"state", "State", ""}}},
	"proxy errors":            {Family: "detail", Title: "Proxy errors", Required: []Requirement{{"available", "boolean"}}},
	"expose list":             {Family: "list", Title: "Exposures", Required: []Requirement{{"items", "array"}, {"items.*.id", "string"}, {"items.*.state", "string"}, {"items.*.url", "string"}}, Columns: []ViewColumn{{"id", "ID", ""}, {"state", "State", ""}, {"url", "URL", ""}}},
	"expose status":           {Family: "detail", Title: "Exposure", Required: []Requirement{{"item", "object"}}},
	"proxy ca status":         {Family: "detail", Title: "Certificate authority", Required: []Requirement{{"item", "object"}, {"trusted", "boolean"}}},
	"backup status":           {Family: "detail", Title: "Backup status", Required: []Requirement{{"item", "object"}}},
	"backup inspect":          {Family: "detail", Title: "Backup", Required: []Requirement{{"item", "object"}}},
	"process list":            {Family: "list", Title: "Processes", Required: []Requirement{{"items", "array"}, {"items.*.command", "string"}, {"items.*.state", "string"}, {"items.*.id", "string"}}, Columns: []ViewColumn{{"command", "Command", ""}, {"state", "State", ""}, {"id", "Execution ID", ""}}},
	"process status":          {Family: "detail", Title: "Process", Required: []Requirement{{"item", "object"}, {"item.command", "string"}, {"item.state", "string"}, {"item.id", "string"}, {"values", "object"}}},
	"process logs":            {Family: "log", Title: "Process logs", Required: []Requirement{{"id", "string"}, {"content", "string"}}},
	"cleanup archives":        {Family: "list", Title: "Cleanup archives", Required: []Requirement{{"items", "array"}}, Columns: []ViewColumn{{"id", "Archive ID", ""}, {"kind", "Kind", ""}, {"source", "Target", ""}, {"archive_state", "State", "archive_state"}, {"expires", "Expires", ""}}},
	"task list":               taskInventory("Tasks", ViewColumn{"title", "Title", ""}, ViewColumn{"state", "Lifecycle", ""}, ViewColumn{"completion_status", "Completion", ""}, ViewColumn{"execution_status", "Execution", ""}, ViewColumn{"id", "ID", ""}),
	"task workstream list":    taskInventory("Workstreams", ViewColumn{"title", "Title", ""}, ViewColumn{"state", "State", ""}, ViewColumn{"completion_status", "Completion", ""}, ViewColumn{"id", "ID", ""}),
	"task validation list":    taskInventory("Validations", ViewColumn{"title", "Title", ""}, ViewColumn{"latest_result", "Result", "result"}, ViewColumn{"required", "Required", "yesno"}, ViewColumn{"id", "ID", ""}),
	"task current":            taskInventory("Active runs", ViewColumn{"task_id", "Task", ""}, ViewColumn{"id", "Run", ""}, ViewColumn{"directory", "Directory", ""}, ViewColumn{"state", "State", ""}),
	"task history":            taskHistoryInventory("Task history"),
	"task workstream history": taskHistoryInventory("Workstream history"),
	"task checkpoint list":    taskInventory("Checkpoints", ViewColumn{"occurred_at", "Time", ""}, ViewColumn{"data", "Summary", "summary"}, ViewColumn{"data", "Run", "run"}),
}

func taskInventory(title string, columns ...ViewColumn) Definition {
	return Definition{Family: "list", Title: title, Required: []Requirement{{"profile", "string"}, {"revision", "number"}, {"items", "array"}}, Columns: columns}
}

func taskHistoryInventory(title string) Definition {
	return taskInventory(title, ViewColumn{"occurred_at", "Time", ""}, ViewColumn{"action", "Action", ""}, ViewColumn{"target_id", "Target", ""}, ViewColumn{"data", "Summary", "summary"})
}

func DefinitionFor(command string) Definition {
	d := readViews[command]
	if d.Family == "" {
		d = operationDefinition(command)
	}
	d.Command = command
	d.Required = append([]Requirement(nil), d.Required...)
	d.Optional = append([]string(nil), d.Optional...)
	d.KnownOmitted = append([]Omission(nil), d.KnownOmitted...)
	d.Columns = append([]ViewColumn(nil), d.Columns...)
	return d
}

func matches(value any, path []string, kind string) bool {
	if len(path) > 0 && path[0] != "" {
		if path[0] == "*" {
			values, ok := value.([]any)
			if !ok {
				return false
			}
			for _, v := range values {
				if !matches(v, path[1:], kind) {
					return false
				}
			}
			return true
		}
		object, ok := value.(map[string]any)
		if !ok {
			return false
		}
		v, exists := object[path[0]]
		return exists && matches(v, path[1:], kind)
	}
	switch kind {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "strings":
		_, ok := stringArray(value)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "number":
		_, ok := value.(json.Number)
		return ok
	}
	return false
}

func buildView(definition Definition, value any, context DisplayContext) (cliui.Document, bool) {
	if definition.Family == "" {
		return cliui.Document{}, false
	}
	for _, requirement := range definition.Required {
		if !matches(value, strings.Split(requirement.Path, "."), requirement.Type) {
			return cliui.Document{}, false
		}
	}
	data, ok := value.(map[string]any)
	if !ok {
		return cliui.Document{}, false
	}
	if definition.Family == "maintenance" {
		return maintenanceView(definition, data), true
	}
	for _, key := range []string{"changed", "replayed", "dry_run"} {
		if value, exists := data[key]; exists {
			if _, valid := value.(bool); !valid {
				return cliui.Document{}, false
			}
		}
	}
	if _, paged := data["page"].(map[string]any); paged && definition.Family == "list" {
		return inventoryView(definition, data, context), true
	}
	if document, handled := purposeView(definition, data); handled {
		// Callers may now omit operation IDs. Return the identity needed for a
		// later retry; recoveryNotes already shows it for uncertain outcomes.
		if data["request_id"] != nil && data["effects"] != "partial" && data["effects"] != "unknown" && data["retry"] != "same_request" {
			return cliui.NewDocument(append(document.Blocks(), selectedFields(data, "request_id"))...), true
		}
		return document, true
	}
	if definition.Family == "list" {
		return inventoryView(definition, data, context), true
	}
	if definition.Family == "update" {
		return updateView(definition, data)
	}
	if definition.Family == "command" {
		return commandInspectView(definition, data)
	}
	if definition.Family == "mutation" || definition.Family == "preview" || definition.Family == "diagnostic" || definition.Family == "task" {
		return operationView(definition, data)
	}
	blocks := []cliui.Block{cliui.Heading(cliui.Literal(definition.Title), 1)}
	consumed := map[string]bool{}
	scopeData := map[string]any{}
	for _, key := range []string{"profile", "directory", "env", "selection", "mode"} {
		if value, ok := data[key]; ok {
			scopeData[key] = value
		} else if item, ok := data["item"].(map[string]any); ok {
			if value, ok := item[key]; ok && (key != "env" || item["inject"] != false) && (key != "directory" || detailLocationScope(definition.Command)) {
				scopeData[key] = value
			}
		}
	}
	blocks = append(blocks, scope(scopeData, consumed)...)
	if definition.Command == "version" || definition.Family == "value" || definition.Family == "log" {
		blocks = append(blocks, identity(data, consumed)...)
	}
	var integrity []cliui.Block
	if verified, exists := data["integrity_verified"].(bool); exists {
		consumed["integrity_verified"] = true
		if verified {
			integrity = append(integrity, cliui.Fields(cliui.Field{Label: cliui.Literal("Integrity"), Value: cliui.Literal("Verified")}))
		} else if definition.Family == "value" {
			integrity = append(integrity, cliui.Paragraph(cliui.Literal("Value integrity was not checked.")))
		} else {
			integrity = append(integrity, cliui.Paragraph(cliui.Literal("Metadata only; value integrity was not checked.")))
		}
	}
	if item, ok := data["item"].(map[string]any); ok {
		consumed["item"] = true
		blocks = append(blocks, detail(item, "item", definition)...)
	}
	if definition.Family == "value" || definition.Family == "log" {
		key := "value"
		if definition.Family == "log" {
			key = "content"
		} else if metadata, valid := data["metadata"].(map[string]any); valid {
			consumed["metadata"] = true
			blocks = append(blocks, detail(metadata, "metadata", definition)...)
		}
		blocks = append(blocks, integrity...)
		integrity = nil
		consumed[key] = true
		content := data[key].(string)
		if definition.Family == "log" && content == "" {
			blocks = append(blocks, cliui.Paragraph(cliui.Literal("No captured output.")))
		} else {
			blocks = append(blocks, cliui.Section(cliui.Literal(title(key)), cliui.Paragraph(display(content))))
		}
	}
	blocks = append(blocks, integrity...)
	blocks = append(blocks, remaining(data, consumed, "", definition)...)
	return cliui.NewDocument(blocks...), true
}

func identity(data map[string]any, consumed map[string]bool) []cliui.Block {
	var fields []cliui.Field
	for _, key := range []string{"name", "id", "command", "version", "commit", "protocol_version", "state", "status", "revision", "request_id"} {
		if value, exists := data[key]; exists && !consumed[key] && scalar(value) {
			fields = append(fields, cliui.Field{Label: cliui.Literal(title(key)), Value: display(value)})
			consumed[key] = true
		}
	}
	if len(fields) > 0 {
		return []cliui.Block{cliui.Fields(fields...)}
	}
	return nil
}

func scope(data map[string]any, consumed map[string]bool) []cliui.Block {
	var fields []cliui.Field
	for _, key := range []string{"profile", "directory", "env", "selection", "mode"} {
		if consumed[key] {
			continue
		}
		if value, exists := data[key]; exists {
			if text, ok := value.(string); ok {
				if key == "selection" && (text == "" || text == "all" && data["_display_bundle_explicit"] != true) {
					consumed[key] = true
					continue
				}
				if key == "mode" && text == "foreground" {
					consumed[key] = true
					continue
				}
				if key == "env" && text == "" {
					text = "common"
				}
				label := map[string]string{"profile": "Profile", "directory": "Directory", "env": "Environment", "selection": "Bundle", "mode": "Mode"}[key]
				fields = append(fields, cliui.Field{Label: cliui.Literal(label), Value: display(text)})
				consumed[key] = true
			}
		}
	}
	if len(fields) == 0 {
		return nil
	}
	return []cliui.Block{cliui.Fields(fields...)}
}

func display(value any) cliui.Text {
	if s, ok := value.(string); ok && s != "" {
		return cliui.Literal(s)
	}
	return cliui.Literal(literal(value))
}

func omit(path string, value any, definition Definition) bool {
	for _, omission := range definition.KnownOmitted {
		if path != omission.Path {
			continue
		}
		switch omission.Rule {
		case "empty-array":
			v, ok := value.([]any)
			return ok && len(v) == 0
		case "empty-object":
			v, ok := value.(map[string]any)
			return ok && len(v) == 0
		case "null":
			return value == nil
		case "notify":
			return value == "notify"
		case "host":
			return value == "host"
		case "local":
			v, ok := value.([]any)
			return ok && len(v) == 1 && v[0] == "local"
		case "default-output":
			v, ok := value.(map[string]any)
			return ok && v["mode"] == "auto" && (len(v) == 1 || len(v) == 3 && v["stdout"] == "" && v["stderr"] == "")
		case "empty-requirements":
			v, ok := value.(map[string]any)
			if !ok || len(v) != 3 {
				return false
			}
			tools, toolsOK := v["tools"].(map[string]any)
			vars, varsOK := v["vars"].([]any)
			secs, secsOK := v["secs"].([]any)
			return toolsOK && varsOK && secsOK && len(tools)+len(vars)+len(secs) == 0
		}
	}
	return false
}

func remaining(data map[string]any, consumed map[string]bool, prefix string, definition Definition) []cliui.Block {
	if definition.Family != "" {
		return detailRemainder(data, consumed, prefix, definition)
	}
	rest := map[string]any{}
	for key, value := range data {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		if !consumed[key] && !omit(path, value, definition) {
			rest[key] = value
		}
	}
	if len(rest) == 0 {
		return nil
	}
	return tree(rest)
}

func detail(data map[string]any, prefix string, definition Definition) []cliui.Block {
	if definition.Family != "" {
		return detailRemainder(data, map[string]bool{}, prefix, definition)
	}
	consumed := map[string]bool{}
	var fields []cliui.Field
	for _, key := range []string{"name", "key", "id", "profile", "state", "status", "completion_status", "execution_status", "env", "inject", "selection", "exec"} {
		value, exists := data[key]
		if !exists || !scalar(value) && key != "exec" {
			continue
		}
		text := display(value)
		if key == "env" && value == "" {
			text = cliui.Literal("common")
		}
		if key == "exec" {
			argv, valid := stringArray(value)
			if !valid {
				continue
			}
			text = cliui.Styled(argvDisplay(argv), cliui.Muted)
		}
		fields = append(fields, cliui.Field{Label: cliui.Literal(title(key)), Value: text})
		consumed[key] = true
	}
	var result []cliui.Block
	if len(fields) > 0 {
		result = append(result, cliui.Fields(fields...))
	}
	return append(result, remaining(data, consumed, prefix, definition)...)
}

func argvDisplay(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		parts[i] = arg
		if arg == "" || strings.ContainsAny(arg, "\"'\\$`;|&<>()*?[]{}") || strings.ContainsFunc(arg, unicode.IsSpace) {
			parts[i] = strconv.Quote(arg)
		}
	}
	if len(parts) == 0 {
		return "[]"
	}
	return strings.Join(parts, " ")
}

func commandInventoryExecution(row map[string]any) cliui.Text {
	argv, _ := stringArray(row["exec"])
	var settings []string
	environment := text(row["env"])
	if row["inject"] == true {
		if environment == "" {
			environment = "common"
		}
		settings = append(settings, "values: "+environment)
	} else if environment != "" {
		settings = append(settings, "env: "+environment)
	}
	if selection := text(row["selection"]); selection != "" && selection != "all" {
		settings = append(settings, "bundle: "+selection)
	}
	if served, ok := stringArray(row["serve"]); ok && len(served) > 0 {
		settings = append(settings, "serves: "+strings.Join(served, ", "))
	}
	if places, ok := stringArray(row["run_on"]); ok && !slices.Equal(places, []string{"local"}) {
		settings = append(settings, "runs on: "+strings.Join(places, ", "))
	}
	if output, ok := row["output"].(map[string]any); ok {
		switch output["mode"] {
		case "raw":
			settings = append(settings, "unmasked output")
		case "redacted":
			settings = append(settings, "masked output")
		}
	}
	if row["values_update"] == "restart" {
		settings = append(settings, "restart on value changes")
	}
	exec := cliui.Styled(argvDisplay(argv), cliui.Muted)
	if service := composeService(row); service != "" {
		exec = cliui.Styled("Compose service "+service, cliui.Muted)
		if len(argv) > 0 {
			exec.Spans = append(exec.Spans, cliui.Span{Text: ": " + argvDisplay(argv)})
		}
	}
	if len(settings) > 0 {
		exec.Spans = append(exec.Spans, cliui.Span{Text: "  [" + strings.Join(settings, "; ") + "]"})
	}
	return exec
}

// composeService names a Docker mode target's service; host commands have none.
func composeService(row map[string]any) string {
	if row["mode"] != "docker" {
		return ""
	}
	compose, _ := row["compose"].(map[string]any)
	return text(compose["service"])
}

func commandInspectView(definition Definition, data map[string]any) (cliui.Document, bool) {
	item := data["item"].(map[string]any)
	if selection, exists := item["selection"]; exists {
		if _, ok := selection.(string); !ok {
			return cliui.Document{}, false
		}
	}
	name := item["name"].(string)
	blocks := []cliui.Block{cliui.Heading(cliui.Literal("Command "+name), 1)}
	consumed := map[string]bool{"item": true}
	blocks = append(blocks, scope(data, consumed)...)
	argv, _ := stringArray(item["exec"])
	fields := []cliui.Field{{Label: cliui.Literal("Exec"), Value: cliui.Styled(argvDisplay(argv), cliui.Muted)}}
	if service := composeService(item); service != "" {
		fields = []cliui.Field{{Label: cliui.Literal("Compose service"), Value: cliui.Literal(service)}}
		if len(argv) > 0 {
			fields = append(fields, cliui.Field{Label: cliui.Literal("Exec"), Value: cliui.Styled(argvDisplay(argv), cliui.Muted)})
		}
	}
	valueInputs := "Disabled"
	environment := item["env"].(string)
	if environment == "" {
		environment = "common"
	}
	selection, _ := item["selection"].(string)
	if item["inject"] == true {
		switch selection {
		case "", "all":
			valueInputs = "All values from " + environment
		case "none":
			valueInputs = "No values selected"
		default:
			valueInputs = "Bundle " + selection + " from " + environment
		}
	} else if item["env"] != "" {
		fields = append(fields, cliui.Field{Label: cliui.Literal("Environment"), Value: cliui.Literal(environment)})
	}
	fields = append(fields, cliui.Field{Label: cliui.Literal("Value injection"), Value: cliui.Literal(valueInputs)})
	if item["inject"] != true && selection != "" && selection != "all" {
		label := "Bundle " + selection
		if selection == "none" {
			label = "No values selected"
		}
		fields = append(fields, cliui.Field{Label: cliui.Literal("Value selection"), Value: cliui.Literal(label)})
	}
	for _, list := range []struct{ name, label string }{{"run_on", "Runs on"}, {"inputs", "Inputs"}, {"outputs", "Outputs"}} {
		if items, ok := stringArray(item[list.name]); ok && !omit("item."+list.name, item[list.name], definition) {
			fields = append(fields, cliui.Field{Label: cliui.Literal(list.label), Value: cliui.Literal(strings.Join(items, ", "))})
		}
	}
	blocks = append(blocks, cliui.Fields(fields...))
	used := map[string]bool{"name": true, "exec": true, "inject": true, "env": true, "selection": true, "mode": true, "compose": true, "run_on": true, "inputs": true, "outputs": true}
	blocks = append(blocks, remaining(item, used, "item", definition)...)
	if observation, ok := data["values"].(map[string]any); ok {
		if observation["reason"] == "declared_only" && observation["state"] == "unknown" && observation["delivered"] == nil {
			// Static configuration does not prove delivery to an execution.
			// Internal revisions/empty identities add no configuration detail.
			consumed["values"] = true
		} else if problem := valueObservationProblem(observation); len(problem) != 0 {
			blocks = append(blocks, problem...)
			consumed["values"] = true
		}
	}
	blocks = append(blocks, remaining(data, consumed, "", definition)...)
	return cliui.NewDocument(blocks...), true
}
