package cli

import (
	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/protocol"
)

func (a *App) catalog() map[string]any {
	commands := make([]map[string]any, 0, len(a.commands))
	for _, command := range a.commands {
		properties := map[string]any{}
		required := []string{}
		for _, option := range command.Options {
			if option.Required {
				required = append(required, option.Name)
			}
			s := stringSchema()
			if option.Boolean {
				s = map[string]any{"type": "boolean"}
			}
			s["description"] = option.Description
			if option.Default != "" {
				s["default"] = option.Default
			}
			if option.Pattern != "" {
				s["pattern"] = option.Pattern
			}
			_, facts := inputRule(option.Pattern, option.MinLength, option.MaxLength, 0)
			if choices, ok := facts["allowed"].([]string); ok {
				s["enum"] = choices
			}
			if option.MinLength != 0 {
				s["minLength"] = option.MinLength
			}
			if option.MaxLength != 0 {
				s["maxLength"] = option.MaxLength
			}
			if option.Repeatable {
				s = map[string]any{"type": "array", "items": s, "minItems": 1, "description": option.Description}
				if option.Unique {
					s["uniqueItems"] = true
				}
			}
			properties[option.Name] = s
		}
		formats := []string{"auto", "text", "json"}
		if machineCommand(command.Name) {
			formats = []string{"auto", "json"}
		}
		properties["format"] = map[string]any{"type": "string", "enum": formats, "default": string(presentation.DefaultFormat), "description": "Root-prefix output format; precedes the command. Native stdout is preserved."}
		argumentSchemas := []any{}
		minimum := 0
		var repeated map[string]any
		for index, argument := range command.Arguments {
			s := map[string]any{"type": "string", "minLength": 1, "description": argument.Name}
			if argument.Pattern != "" {
				s["pattern"] = argument.Pattern
			}
			if argument.Required {
				minimum = index + 1
			}
			if argument.Repeatable && index == len(command.Arguments)-1 {
				repeated = s
				continue
			}
			argumentSchemas = append(argumentSchemas, s)
		}
		argsSchema := map[string]any{"type": "array", "minItems": minimum}
		if len(argumentSchemas) > 0 {
			argsSchema["prefixItems"] = argumentSchemas
		}
		if repeated != nil {
			argsSchema["items"] = repeated
		} else {
			argsSchema["maxItems"] = len(command.Arguments)
		}
		if command.UniqueArgs {
			argsSchema["uniqueItems"] = true
		}
		properties["args"] = argsSchema
		if minimum > 0 {
			required = append(required, "args")
		}
		if command.ChildArgs {
			properties["child_args"] = map[string]any{"type": "array", "items": stringSchema(), "description": "Arguments after the configured command name, optionally separated by --; devtools options precede the name. Without a name, -- introduces the program and its arguments."}
		}
		input := object(properties, required...)
		if len(required) == 0 {
			delete(input, "required")
		}
		if command.InputOneOf != nil {
			input["oneOf"] = command.InputOneOf
		}
		if conditions := command.inputConditions(); conditions != nil {
			input["allOf"] = conditions
		}
		if command.ChildArgs {
			input["anyOf"] = []any{
				map[string]any{"required": []string{"args"}, "properties": map[string]any{"args": map[string]any{"minItems": 1}}},
				map[string]any{"required": []string{"child_args"}, "properties": map[string]any{"child_args": map[string]any{"minItems": 1}}},
			}
		}
		entry := map[string]any{"name": command.Name, "aliases": command.Aliases, "description": command.Description, "options": command.Options, "arguments": command.Arguments, "accepts_child_args": command.ChildArgs, "output_mode": command.OutputMode, "input_schema": input}
		if command.OutputMode == OutputJSON {
			entry["output_schema"] = command.Output()
		}
		if collection := command.Collection; collection != nil {
			entry["collection"] = map[string]any{"scope": collection.Scope, "default_limit": 50, "maximum_limit": 200, "default_sort": collection.Query.DefaultSort, "default_order": collection.Query.DefaultOrder, "time_fields": mapKeys(collection.Query.Times), "columns": collection.Columns, "default_columns": collection.DefaultColumns, "views": collection.View, "snapshot_ttl_seconds": 1800}
		}
		entry["presentation"] = commandPresentation(command)
		entry["examples"] = commandExamples(command)
		if workflow := commandWorkflow(command); len(workflow) > 0 {
			entry["workflow"] = workflow
		}
		if example := bodyExample(command); example != nil {
			entry["body_example"] = example
		}
		if command.BodySchema != nil {
			entry["body_schema"] = command.BodySchema()
		}
		commands = append(commands, entry)
	}
	return map[string]any{
		"protocol_version": protocol.ProtocolVersion,
		"global_options":   globalOptions(),
		"commands":         commands,
		"transport": map[string]any{
			"input":             "CLI flags and positional args. For command run, devtools options precede the command name and all following tokens are child_args; an optional -- immediately after the name is a separator. Without a name, -- introduces the program and its arguments. Schemas describe parsed inputs, not a JSON stdin endpoint. Variable/secret set --stdin reads a raw UTF-8 value.",
			"success":           "Read output_mode and presentation together. Structured json commands support --format auto|text|json before the command; DEVTOOLS_FORMAT is the fallback preference. Auto selects JSON for known agent signals or non-terminal stdout, otherwise text. Schema/config schema always use JSON. Help, artifact and passthrough preserve native stdout.",
			"failure":           "Devtools errors use the selected format on stderr; machine discovery and malformed format inputs use JSON. The format follows stdout selection even when stderr is a terminal. Existing interactive prompts or child streams may precede a diagnostic; stderr as a whole is not necessarily one envelope. Child exit/signal and output protection are preserved.",
			"output_modes":      []OutputMode{OutputJSON, OutputText, OutputArtifact, OutputPassthrough},
			"output_schema":     "Describes data inside the JSON success envelope, and is present only for structured json commands. Text layout/style is not a machine parsing contract; request --format json for stable data.",
			"interactive":       true,
			"interactive_input": "Profile export/import and backup create/inspect/restore can prompt for a passphrase on a terminal. Use --passphrase-file or --passphrase-stdin for non-interactive passphrase operations.",
			"help_flags":        []string{"--help", "-h"},
		},
		"exit_codes": map[string]string{"0": "success", "1": "I/O or private storage failure", "2": "invalid input or dotenv syntax", "3": "lookup, configuration, state, conflict, or precondition failure; inspect error.code and error.details", "126": "configured command could not be executed", "127": "command run child executable not found", "130": "canceled; command run otherwise preserves child exit code or 128 + signal"},
		"response_schema": map[string]any{
			"$schema":              "https://json-schema.org/draft/2020-12/schema",
			"type":                 "object",
			"properties":           map[string]any{"schema_version": map[string]any{"const": protocol.EnvelopeVersion}, "ok": map[string]any{"type": "boolean"}, "data": map[string]any{}, "error": object(map[string]any{"code": stringSchema(), "message": stringSchema(), "details": configcontract.Definition("ErrorDetails")}, "code", "message", "details")},
			"required":             []string{"schema_version", "ok"},
			"additionalProperties": false,
			"oneOf": []any{
				map[string]any{"properties": map[string]any{"ok": map[string]any{"const": true}}, "required": []string{"data"}, "not": map[string]any{"required": []string{"error"}}},
				map[string]any{"properties": map[string]any{"ok": map[string]any{"const": false}}, "required": []string{"error"}, "not": map[string]any{"required": []string{"data"}}},
			},
		},
		"$defs": map[string]any{"catalog": map[string]any{"type": "object", "required": []string{"protocol_version", "global_options", "commands", "transport", "exit_codes", "response_schema", "$defs"}, "properties": map[string]any{"protocol_version": map[string]any{"const": protocol.ProtocolVersion}, "global_options": map[string]any{"type": "array", "items": map[string]any{"type": "object"}}, "commands": map[string]any{"type": "array", "items": map[string]any{"type": "object"}}, "transport": map[string]any{"type": "object"}, "exit_codes": map[string]any{"type": "object"}, "response_schema": map[string]any{"type": "object"}, "$defs": map[string]any{"type": "object"}}, "additionalProperties": false}},
	}
}

func machineCommand(name string) bool { return name == "schema" || name == "config schema" }

func commandPresentation(command Command) map[string]any {
	if machineCommand(command.Name) {
		return map[string]any{"formats": []string{"json"}, "default": "json"}
	}
	if command.OutputMode != OutputJSON {
		return map[string]any{"formats": []string{}, "default": "native"}
	}
	return map[string]any{"formats": []string{"json", "text"}, "default": string(presentation.DefaultFormat)}
}

func globalOptions() []map[string]any {
	return []map[string]any{
		{"name": "format", "values": []string{"auto", "text", "json"}, "default": string(presentation.DefaultFormat), "environment": "DEVTOOLS_FORMAT", "placement": "root-prefix"},
		{"name": "isolated-root", "value_name": "PATH", "placement": "root-prefix"},
	}
}
