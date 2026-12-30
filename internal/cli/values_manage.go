package cli

import (
	"context"

	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
)

func guardMutation(command *Command, createOnly bool) {
	command.Options = append(command.Options,
		Option{Name: "revision", Pattern: "^[0-9a-f]{64}$", Description: "Expected profile edit revision from values revision."},
		editConditionOption(), requestIDOption(uuidPattern, supplied("revision"), supplied("if-match")))
	if createOnly {
		command.Options = append(command.Options, Option{Name: "create-only", Boolean: true, Description: "Reject an existing exact-layer slot, including expired values. Requires --if-match or --revision."})
	}
	command.extendOutput(func(schema map[string]any) {
		properties := schema["properties"].(map[string]any)
		properties["revision"] = stringSchema()
		properties["replayed"] = map[string]any{"type": "boolean"}
	})
}

// This matches the schema constraint before a writer consumes file/stdin input.
func mutationGuard(options map[string]string) (bool, *protocol.Error) {
	_, revision := options["revision"]
	_, match := options["if-match"]
	_, requestID := options["request-id"]
	_, createOnly := options["create-only"]
	guarded := revision || match
	if revision && match || guarded != requestID || createOnly && !guarded {
		return false, argumentError("A guarded mutation requires --if-match or --revision. The CLI supplies its operation request ID.", "revision")
	}
	return guarded, nil
}

func managedChangeResultSchema() map[string]any {
	item := object(map[string]any{"key": stringSchema(), "kind": map[string]any{"enum": []string{"variable", "secret"}}, "action": stringSchema()}, "key", "kind", "action")
	return object(map[string]any{
		"profile": stringSchema(), "changed": map[string]any{"type": "boolean"},
		"revision": stringSchema(), "replayed": map[string]any{"type": "boolean"},
		"bundle": stringSchema(), "warnings": warningsSchema(), "items": arraySchema(item),
		"applicable": map[string]any{"type": "boolean"},
	}, "profile", "changed", "revision", "replayed")
}

func editTokensSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": editTokenSchema()}
}

func (a *App) registerValueManagement() {
	options := append(profileOptions(true),
		Option{Name: "revision", Pattern: "^[0-9a-f]{64}$", Description: "Expected profile edit revision from values revision."}, editConditionOption(),
		requestIDOption(uuidPattern),
		Option{Name: "replace", Boolean: true, Description: "Permit replacing a nonexpired secret slot; preserve its expiry."})
	a.commands = append(a.commands, Command{Name: "secret generate", Aliases: []string{"sec generate"}, Description: "Store 32 cryptographically random bytes as unpadded base64url; return metadata only. Exact-layer creation is the default.", Options: options, Arguments: []Argument{{Name: "key", Required: true, Pattern: values.KeyPattern}}, Output: managedChangeResultSchema, Run: func(ctx context.Context, _ IO, r Request) (any, *protocol.Error) {
		store, e := a.store(r.Options)
		if e != nil {
			return nil, e
		}
		return store.Apply(ctx, values.Change{Action: "secret.generate", Key: r.Args[0], Env: r.Options["env"], Revision: r.Options["revision"], IfMatch: r.Options["if-match"], RequestID: r.Options["request-id"], Generate: &values.GenerateChange{Replace: r.Options["replace"] == "true"}})
	}})
	selectors := append(profileOptions(true),
		Option{Name: "key", Pattern: values.KeyPattern, Completion: completeValueKey, Description: "Observe this shared value at the selected layer, including an absent slot."},
		Option{Name: "target-env", Pattern: project.ProfilePattern, Completion: completeEnv, Description: "Observe an existing or absent environment name."},
		Option{Name: "bundle", Pattern: project.ProfilePattern, Completion: completeBundle, Description: "Observe an existing or absent shared bundle."})
	a.commands = append(a.commands, Command{Name: "values revision", Description: "Read the profile edit revision without values or unlocking; this token is not permission.", Options: selectors, Output: func() map[string]any {
		return object(map[string]any{"edit_token": editTokenSchema(), "profile": stringSchema(), "env": stringSchema(), "revision": stringSchema(), "integrity_verified": map[string]any{"const": false}}, "profile", "env", "revision", "integrity_verified")
	}, Run: func(ctx context.Context, _ IO, r Request) (any, *protocol.Error) {
		store, e := a.store(r.Options)
		if e != nil {
			return nil, e
		}
		view, e := store.InspectTarget(ctx, r.Options["env"], r.Options["key"], r.Options["target-env"], r.Options["bundle"])
		if e != nil {
			return nil, e
		}
		result := map[string]any{"profile": view.Profile, "env": view.Env, "revision": view.Revision, "integrity_verified": false}
		if view.EditToken != "" {
			result["edit_token"] = view.EditToken
		}
		return result, nil
	}})
	output := func() map[string]any {
		timestamp := map[string]any{"type": []string{"string", "null"}, "format": "date-time"}
		item := object(map[string]any{"request_id": stringSchema(), "state": map[string]any{"enum": []string{"completed", "expired"}}, "result": managedChangeResultSchema(), "created_at": timestamp, "expires_at": timestamp}, "request_id", "state", "created_at", "expires_at")
		return object(map[string]any{"profile": stringSchema(), "item": item}, "profile", "item")
	}
	a.commands = append(a.commands, Command{Name: "values request show", Description: "Read saved operation metadata using an existing warm session; never executes a missing request.", Options: profileOptions(false), Arguments: []Argument{{Name: "request-id", Required: true, Pattern: uuidPattern}}, Output: output, Run: func(ctx context.Context, _ IO, r Request) (any, *protocol.Error) {
		store, e := a.store(r.Options)
		if e != nil {
			return nil, e
		}
		return store.InspectRequest(ctx, r.Args[0])
	}})
}
