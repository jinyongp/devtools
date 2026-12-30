package cli

import (
	"context"
	"path/filepath"
	"strconv"

	"github.com/jinyongp/devtools/internal/cleanup"
	"github.com/jinyongp/devtools/internal/idref"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
)

type cleanupPreview struct {
	cleanup.Plan
	NextActions []protocol.Remedy `json:"next_actions,omitempty"`
}

// cleanupRecordActions adds the network guidance to a preview. Cleanup never
// writes hosts, so orphaned records stay with proxy prune, and a missing
// location that still has records offers instance move first.
func (a *App) cleanupRecordActions(ctx context.Context, streams IO, r Request, data string, items []cleanup.Item) []protocol.Remedy {
	records, ok := a.storedRecords(ctx, streams)
	if !ok {
		return nil
	}
	actions := []protocol.Remedy{}
	for _, item := range items {
		if item.Kind != "missing_instance" {
			continue
		}
		for _, location := range records.Missing {
			if location.InstanceID == item.Source {
				actions = append(actions, location.MoveAction(r.Invocation))
			}
		}
	}
	count := records.Orphans()
	if profile := r.Options["profile"]; profile != "" {
		names, e := profilekey.ReadRegistry(data)
		if e != nil {
			return actions
		}
		count = records.OrphansOfProfile(names.Resolve(profile).Storage)
	}
	if count.Total() > 0 {
		actions = append(actions, count.Action("removed routes", r.Invocation))
	}
	return actions
}

func (a *App) registerCleanup() {
	maintenanceOutput := func() map[string]any {
		item := object(map[string]any{"id": stringSchema(), "kind": stringSchema(), "reason": stringSchema(), "eligible": boolSchema(), "changed": boolSchema()}, "id", "kind", "reason", "eligible", "changed")
		count := map[string]any{"type": "integer", "minimum": 0}
		return object(map[string]any{"items": arraySchema(item), "examined": count, "changed": count, "reclaimed_bodies": count, "has_more": boolSchema(), "dry_run": boolSchema(), "verification_pending": boolSchema()}, "items", "examined", "changed", "reclaimed_bodies", "has_more", "dry_run", "verification_pending")
	}
	a.commands = append(a.commands, Command{Name: "cleanup maintain", Description: "Inspect or run a bounded pass of automatic artifact retention; does not purge manual archives or user tasks.", Options: []Option{{Name: "profile", Pattern: project.ProfilePattern, Description: "Restrict maintenance to one profile."}, {Name: "limit", Default: "32", Pattern: positiveIntegerPattern, Description: "Maximum owned artifacts examined, from 1 to 200."}, {Name: "dry-run", Boolean: true, Description: "Report eligibility without changing artifacts or the saved position."}}, Output: maintenanceOutput, Run: func(ctx context.Context, _ IO, r Request) (any, *protocol.Error) {
		dirs, err := a.currentPaths()
		if err != nil {
			return nil, argumentError("Cannot resolve directories.", "")
		}
		dir, condition := a.dataDirectory()
		if condition != nil {
			return nil, condition
		}
		if filepath.Clean(dirs.Data) != filepath.Clean(filepath.Dir(dir)) {
			dirs.Cache = ""
		}
		limit, err := strconv.Atoi(r.Options["limit"])
		if err != nil || limit < 1 || limit > 200 {
			return nil, argumentError("--limit must be between 1 and 200.", "cleanup maintain")
		}
		return (cleanup.Engine{Data: filepath.Dir(dir), Cache: dirs.Cache, Config: dirs.Config}).Maintain(ctx, r.Options["profile"], limit, r.Options["dry-run"] == "true")
	}})
	descriptions := map[string]string{
		"preview":  "Preview recoverable storage cleanup.",
		"apply":    "Archive selected items from a cleanup preview.",
		"archives": "List recoverable cleanup archives.",
		"restore":  "Restore one cleanup archive.",
		"purge":    "Permanently remove one eligible cleanup archive payload.",
	}
	for _, action := range []string{"preview", "apply", "archives", "restore", "purge"} {
		output := func() map[string]any {
			entry := map[string]any{"type": "object"}
			items := map[string]any{"type": "array", "items": entry}
			switch action {
			case "preview":
				bucket := object(map[string]any{"kind": stringSchema(), "lifecycle": stringSchema(), "scope": map[string]any{"enum": []string{"profile", "root"}}, "verification": stringSchema(), "cleanup_eligible": boolSchema(), "reason": stringSchema(), "files": map[string]any{"type": "integer", "minimum": 0}, "logical_items": map[string]any{"type": "integer", "minimum": 0}, "bytes": map[string]any{"type": "integer", "minimum": 0}}, "kind", "lifecycle", "scope", "verification", "cleanup_eligible", "reason", "files", "logical_items", "bytes")
				inventory := object(map[string]any{"verification": map[string]any{"enum": []string{"verified", "verification_pending"}}, "profile": stringSchema(), "buckets": arraySchema(bucket)}, "verification")
				return object(map[string]any{"id": stringSchema(), "expires": stringSchema(), "items": items, "retention": inventory, "next_actions": arraySchema(remedySchema())}, "id", "expires", "items", "retention")
			case "apply":
				return object(remainingRecordFields(map[string]any{"items": items, "changed": map[string]any{"type": "boolean"}, "replayed": map[string]any{"type": "boolean"}}), "items", "changed", "replayed")
			case "restore", "purge":
				return changedItemOutput(entry)
			}
			return object(map[string]any{"items": items}, "items")
		}
		c := Command{Name: "cleanup " + action, Description: descriptions[action], Options: []Option{}, Output: output}
		if action == "preview" {
			c.Options = profileOptions(false)
		}
		if action == "apply" {
			c.Arguments = []Argument{{Name: "plan-id", Required: true, Pattern: idref.UUIDPattern}}
			c.Options = []Option{{Name: "item", Repeatable: true, Required: true, Pattern: idref.UUIDPattern, Description: "Candidate UUID or unique prefix; repeat for selected candidates."}, requestIDOption(uuidPattern)}
		}
		if action == "restore" || action == "purge" {
			c.Arguments = []Argument{{Name: "archive-id", Required: true, Pattern: idref.UUIDPattern}}
		}
		c.Run = func(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
			dirs, err := a.currentPaths()
			if err != nil {
				return nil, argumentError("Cannot resolve directories.", "")
			}
			d, e := a.dataDirectory()
			if e != nil {
				return nil, e
			}
			engine := cleanup.Engine{Data: filepath.Dir(d), Cache: dirs.Cache, Config: dirs.Config}
			switch action {
			case "preview":
				plan, e := engine.Preview(ctx, r.Options["profile"])
				if e != nil {
					return plan, e
				}
				return cleanupPreview{plan, a.cleanupRecordActions(ctx, streams, r, filepath.Dir(d), plan.Items)}, nil
			case "apply":
				result, err := engine.Apply(ctx, r.Args[0], r.ListOptions["item"], r.Options["request-id"])
				out := map[string]any{"items": append([]cleanup.Archive{}, result.Archives...), "changed": len(result.Archives) > 0, "replayed": result.Replayed}
				if err == nil {
					removed := []string{}
					for _, archive := range result.Archives {
						if archive.Kind == "missing_instance" {
							removed = append(removed, archive.Source)
						}
					}
					a.addRemainingRecords(ctx, streams, r, out, removed)
				}
				return out, err
			case "archives":
				items, e := engine.Archives()
				return map[string]any{"items": items}, e
			case "restore":
				item, changed, err := engine.Restore(ctx, r.Args[0])
				return map[string]any{"item": item, "changed": changed}, err
			case "purge":
				item, changed, err := engine.Purge(ctx, r.Args[0])
				return map[string]any{"item": item, "changed": changed}, err
			}
			return nil, nil
		}
		a.commands = append(a.commands, c)
	}
}
