package presentation

import (
	"fmt"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
)

// A server is shown only when it is not the one a provider uses by default.
var defaultServers = map[string]string{"infisical": "https://app.infisical.com"}

// syncState describes a key between the vault and one provider.
func syncState(state, provider string) string {
	switch state {
	case "vault_only":
		return "Only in vault"
	case "remote_only":
		return "Only in " + provider
	case "same_name":
		return "Not shared"
	case "in_sync":
		return "In sync"
	case "vault_changed":
		return "Changed in vault"
	case "remote_changed":
		return "Changed in " + provider
	case "conflict":
		return "Changed on both sides"
	case "remote_deleted":
		return "Deleted in " + provider
	case "vault_deleted":
		return "Deleted in vault"
	case "absent":
		return "Not found"
	case "unknown":
		return "Not checked"
	}
	return strings.ReplaceAll(state, "_", " ")
}

var syncReasons = map[string]string{"invalid_name": "not a valid variable name", "invalid_value": "contains a NUL byte", "value_hidden": "no permission to read it"}

// syncScope shows which environment exchanges values with which place.
func syncScope(profile, env, provider string, remote map[string]any, linked bool) cliui.Block {
	if env == "" {
		env = "common"
	}
	fields := []cliui.Field{{Label: cliui.Literal("Profile"), Value: cliui.Literal(profile)}, {Label: cliui.Literal("Environment"), Value: cliui.Literal(env)}}
	if remote != nil {
		place := text(remote["name"]) + " / " + text(remote["env"])
		if linked {
			place += " (newly linked)"
		}
		fields = append(fields, cliui.Field{Label: cliui.Literal("Remote"), Value: cliui.Literal(place)})
		if folder := text(remote["path"]); folder != "/" {
			fields = append(fields, cliui.Field{Label: cliui.Literal("Folder"), Value: cliui.Literal(folder)})
		}
		if host := text(remote["host"]); host != defaultServers[provider] {
			fields = append(fields, cliui.Field{Label: cliui.Literal("Server"), Value: cliui.Literal(host)})
		}
	}
	return cliui.Fields(fields...)
}

func countedKeys(count int) string {
	if count == 1 {
		return "1 key"
	}
	return fmt.Sprintf("%d keys", count)
}

func valuePullView(data map[string]any) cliui.Document {
	provider, preview := title(text(data["provider"])), data["dry_run"] == true
	var rows []any
	var bothSides, deleted, skipped []string
	shared, unchanged := 0, map[string]int{}
	items, _ := data["items"].([]any)
	for _, value := range items {
		item, _ := value.(map[string]any)
		key, state := text(item["key"]), text(item["state"])
		switch action := text(item["action"]); action {
		case "skip":
			skipped = append(skipped, key+" ("+syncReasons[text(item["reason"])]+")")
		case "unchanged":
			switch state {
			case "same_name":
				bothSides = append(bothSides, key)
			case "remote_deleted":
				deleted = append(deleted, key)
			default:
				unchanged[state]++
			}
		default:
			if action == "share" {
				shared++
			}
			rows = append(rows, map[string]any{"kind": item["kind"], "key": key, "change": syncState(state, provider), "action": action})
		}
	}

	message := "Pulled " + countedKeys(len(rows)) + " from " + provider + "."
	columns := []ViewColumn{{"kind", "Kind", ""}, {"key", "Key", ""}, {"action", "Action", ""}}
	switch {
	case preview:
		message = "Preview: Pull from " + provider + "."
		columns = []ViewColumn{{"kind", "Kind", ""}, {"key", "Key", ""}, {"change", "State", ""}, {"action", "Action", ""}}
	case len(rows) == 0:
		message = "No changes to values."
	case shared == len(rows):
		message = "Shared " + countedKeys(shared) + " with " + provider + ". The values were already the same."
		if shared == 1 {
			message = "Shared 1 key with " + provider + ". The value was already the same."
		}
	}
	remote, _ := data["remote"].(map[string]any)
	blocks := []cliui.Block{outcomeHeading(message), syncScope(text(data["profile"]), text(data["env"]), text(data["provider"]), remote, data["link_created"] == true)}
	if len(rows) > 0 {
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: columns}, rows))
	}
	note := func(text string) { blocks = append(blocks, cliui.Paragraph(cliui.Words(text))) }
	var counts []string
	for _, state := range []string{"in_sync", "vault_changed", "vault_only", "vault_deleted"} {
		if count := unchanged[state]; count > 0 {
			label := syncState(state, provider)
			counts = append(counts, fmt.Sprintf("%d %s", count, strings.ToLower(label[:1])+label[1:]))
		}
	}
	if len(counts) > 0 {
		note("Not changed: " + strings.Join(counts, ", ") + ".")
	}
	if len(bothSides) > 0 {
		note("On both sides but not shared: " + strings.Join(bothSides, ", ") + ".")
	}
	if len(deleted) > 0 {
		note("Deleted in " + provider + ", kept in vault: " + strings.Join(deleted, ", ") + ".")
	}
	if len(skipped) > 0 {
		note("Not stored: " + strings.Join(skipped, ", ") + ".")
	}
	if preview {
		note("No changes were applied.")
	}
	if data["applicable"] == false {
		note("This preview cannot be applied until its conflicts are resolved.")
	}
	return cliui.NewDocument(append(blocks, inventoryActionNotes(data)...)...)
}

// syncErrorBlocks shows where a transfer stopped, at which keys, or which
// places can be chosen.
func syncErrorBlocks(target, facts map[string]any) []cliui.Block {
	provider := title(text(facts["provider"]))
	remote, _ := facts["remote"].(map[string]any)
	blocks := []cliui.Block{syncScope(text(target["profile"]), text(target["env"]), text(facts["provider"]), remote, false)}
	rows := func(value any, columns []ViewColumn, row func(map[string]any) map[string]any) {
		items, _ := value.([]any)
		var cells []any
		for _, value := range items {
			item, _ := value.(map[string]any)
			cells = append(cells, row(item))
		}
		if len(cells) > 0 {
			blocks = append(blocks, inventoryTable(inventoryLayout{columns: columns}, cells))
		}
	}
	rows(facts["sync_items"], []ViewColumn{{"key", "Key", ""}, {"change", "State", ""}}, func(item map[string]any) map[string]any {
		return map[string]any{"key": item["key"], "change": syncState(text(item["state"]), provider)}
	})
	rows(facts["remote_choices"], []ViewColumn{{"name", "Name", ""}, {"project", "Project", ""}, {"envs", "Environments", ""}}, func(item map[string]any) map[string]any {
		envs, _ := stringArray(item["envs"])
		return map[string]any{"name": item["name"], "project": item["project"], "envs": strings.Join(envs, ", ")}
	})
	return blocks
}
