package values

import "github.com/jinyongp/devtools/internal/protocol"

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
	default:
		// Vault failures keep their store-aware guidance in one table.
		guidance, known := vaultGuidance[e.Code]
		if !known || guidance.recovery == nil {
			return
		}
		reason, _ := e.Details["reason"].(string)
		refined := guidance.recovery(root, reason)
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
