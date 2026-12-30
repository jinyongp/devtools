package values

import "github.com/jinyongp/devtools/internal/protocol"

func (s ModernStore) recoverChange(e *protocol.Error, c Change) {
	if e == nil {
		return
	}
	Recover(e, s.root(), s.Profile, c.Env, c.RequestID, s.Invocation)
	if e.Code != "revision_conflict" {
		return
	}
	kind := "target"
	if c.Revision != "" {
		kind = "revision"
	} else if match, err := protocol.ParseEditCondition("", c.IfMatch); err == nil && match.Preview {
		kind = "preview"
	}
	e.Details["facts"] = map[string]any{"condition_kind": kind}
	if kind == "revision" {
		return
	}
	args := []string{"devtools", "values", "revision", "--profile", s.Profile}
	message := "Review the current target. Use a new edit condition and UUID for a revised request."
	switch {
	case c.Bundle != nil:
		e.Message = "The selected bundle, destination or membership changed. Review the bundle and preview the edit again."
		args = append(args, "--bundle", c.Bundle.Name)
	case c.Import != nil:
		e.Message = "The selected keys, import options or bundle changed. Review the input and repeat the import preview."
		args = []string{"devtools", "import", "--profile", s.Profile, "--dry-run"}
		if c.Env != "" {
			args = append(args, "--env", c.Env)
		}
		if c.Import.Bundle != "" {
			args = append(args, "--bundle", c.Import.Bundle)
		}
		if c.Import.Overwrite {
			args = append(args, "--overwrite")
		}
		for _, key := range c.Import.Variables {
			args = append(args, "--var", key)
		}
		e.Details["remedies"] = []protocol.Remedy{protocol.LocalAction(args, []string{"file"}, "Preview the original input file and review the new classification before applying it.", "read").Remedy(s.Invocation)}
		return
	case c.Key != "":
		e.Message = "The value slot, its inherited source or its profile identity changed. Review the current layer before saving."
		args = append(args, "--key", c.Key)
		if c.Env != "" {
			args = append(args, "--env", c.Env)
		}
	case c.Action == "env.create" || c.Action == "env.remove":
		e.Message = "The selected environment or its contents changed. Review the environment before saving."
		args = append(args, "--target-env", c.Env)
	default:
		return
	}
	e.Details["remedies"] = []protocol.Remedy{protocol.LocalAction(args, nil, message, "read").Remedy(s.Invocation)}
}

// Recover annotates known conditions using the store that observed them. Reading
// the key slot here never starts a session or attempts native authentication.
func Recover(e *protocol.Error, root, profile, env, requestID string, scope protocol.InvocationContext) {
	if e == nil {
		return
	}
	if e.Details == nil {
		e.Details = map[string]any{}
	}
	if profile != "" {
		e.Details["profile"] = profile
	}
	e.Details["env"] = env
	var action protocol.Action
	switch e.Code {
	case "revision_conflict":
		e.Details["retry"] = "after_refresh"
		action = protocol.LocalAction([]string{"devtools", "values", "revision", "--profile", profile}, nil, "Read the current revision, review changed state, and reassess the edit before retrying.", "read")
	case "request_conflict":
		e.Details["retry"] = "inspect_first"
		action = protocol.LocalAction([]string{"devtools", "values", "request", "show", requestID, "--profile", profile}, nil, "Inspect saved request metadata. A lost response requires the original UUID and identical input; a new intent requires a state review and a new UUID.", "read")
	case "invalid_storage":
		if !LinksUnreadable(e) {
			return
		}
		e.Details["retry"] = "after_dependency_change"
		action = protocol.LocalAction([]string{"devtools", "values", "unlink", "--profile", profile}, nil, "Forget all links of this profile, then pull or push again to link.", "value_write")
	default:
		// Vault failures keep their store-aware guidance in one table.
		guidance, known := vaultGuidance[e.Code]
		if !known || guidance.recovery == nil {
			return
		}
		reason, _ := e.Details["reason"].(string)
		refined := guidance.recovery(root, reason, scope.IsolatedRoot != "")
		if refined.action.Argv == nil {
			return
		}
		if refined.message != "" {
			e.Message = refined.message
		}
		e.Details["retry"] = refined.retry
		if refined.reason != "" {
			e.Details["reason"] = refined.reason
		}
		action = refined.action
	}
	e.Details["remedies"] = []protocol.Remedy{action.Remedy(scope)}
}
