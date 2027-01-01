package protocol

// Failures of commands on other computers name hosts, paths and references, but
// no value. Each field is copied by name.
func projectRemoteFacts(out, input map[string]any) {
	if host, ok := input["remote_host"].(string); ok && host != "" {
		out["remote_host"] = host
	}
	for field, names := range map[string][]string{"remote_kept": {"kind", "name", "saved"}, "remote_runs": {"id", "command", "host", "started_at"}} {
		items := diagnosticArray(input[field])
		if items == nil {
			continue
		}
		result := []any{}
		for _, item := range items {
			result = append(result, stringFields(diagnosticObject(item), names...))
		}
		out[field] = result
	}
	if names := diagnosticArray(input["remote_names"]); names != nil {
		result := []any{}
		for _, name := range names {
			if text, ok := name.(string); ok {
				result = append(result, text)
			}
		}
		out["remote_names"] = result
	}
}
