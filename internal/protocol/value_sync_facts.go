package protocol

// Provider failures name places and keys, never a value. Each field is copied
// by name, so an unexpected one cannot reach the public diagnostic.
func projectValueSyncFacts(out, input map[string]any) {
	if provider, ok := input["provider"].(string); ok && diagnosticOption.MatchString(provider) {
		out["provider"] = provider
	}
	if remote := diagnosticObject(input["remote"]); remote != nil {
		out["remote"] = stringFields(remote, "host", "project_id", "project", "name", "env", "path")
	}
	if items := diagnosticArray(input["sync_items"]); items != nil {
		result := []any{}
		for _, item := range items {
			result = append(result, stringFields(diagnosticObject(item), "key", "state", "reason"))
		}
		out["sync_items"] = result
	}
	if choices := diagnosticArray(input["remote_choices"]); choices != nil {
		result := []any{}
		for _, item := range choices {
			choice := diagnosticObject(item)
			envs := []any{}
			for _, env := range diagnosticArray(choice["envs"]) {
				if name, ok := env.(string); ok {
					envs = append(envs, name)
				}
			}
			value := stringFields(choice, "project", "name")
			value["envs"] = envs
			result = append(result, value)
		}
		out["remote_choices"] = result
	}
}

func stringFields(source map[string]any, names ...string) map[string]any {
	result := map[string]any{}
	for _, name := range names {
		if value, ok := source[name].(string); ok {
			result[name] = value
		}
	}
	return result
}
