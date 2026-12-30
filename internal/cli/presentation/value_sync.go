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
	case "unchanged":
		return "No changes"
	case "unknown":
		return "Not checked"
	}
	return strings.ReplaceAll(state, "_", " ")
}

// syncReason explains why a key cannot be copied.
func syncReason(reason, provider string) string {
	switch reason {
	case "invalid_name":
		return "not a valid variable name"
	case "invalid_value":
		return "contains a NUL byte"
	case "value_hidden":
		return "no permission to read it"
	case "empty_value":
		return "empty values are not accepted"
	case "outer_whitespace":
		return "spaces or line breaks around the value would be removed"
	case "reference":
		return "${...} in the value would be replaced"
	case "remote_reference":
		return "it is a reference in " + provider
	case "imported":
		return provider + " imports it from another place"
	case "expired":
		return "the value has expired"
	case "inherited":
		return "only common has a value"
	}
	return ""
}

// syncScope shows which environment exchanges values with which place.
func syncScope(profile, env, provider string, remote map[string]any, linked bool) cliui.Block {
	return cliui.Fields(append([]cliui.Field{{Label: cliui.Literal("Profile"), Value: cliui.Literal(profile)}}, syncPlace(env, provider, remote, linked)...)...)
}

func syncPlace(env, provider string, remote map[string]any, linked bool) []cliui.Field {
	if env == "" {
		env = "common"
	}
	fields := []cliui.Field{{Label: cliui.Literal("Environment"), Value: cliui.Literal(env)}}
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
	return fields
}

// syncStatusView lists every shared key and counts the others.
func syncStatusView(data map[string]any) cliui.Document {
	blocks := []cliui.Block{cliui.Heading(cliui.Literal("Value sync for "+text(data["profile"])), 1)}
	note := func(text string) { blocks = append(blocks, cliui.Paragraph(cliui.Words(text))) }
	links, _ := data["items"].([]any)
	for _, value := range links {
		link, _ := value.(map[string]any)
		name := text(link["provider"])
		remote, _ := link["remote"].(map[string]any)
		fields := append([]cliui.Field{{Label: cliui.Literal("Provider"), Value: cliui.Literal(title(name))}}, syncPlace(text(link["env"]), name, remote, false)...)
		blocks = append(blocks, cliui.Fields(append(fields, cliui.Field{Label: cliui.Literal("Last synced"), Value: cliui.Literal(text(link["last_synced_at"]))})...))
		var rows []any
		private := 0
		keys, _ := link["keys"].([]any)
		for _, value := range keys {
			key, _ := value.(map[string]any)
			if state := text(key["state"]); state == "vault_only" {
				private++
			} else {
				rows = append(rows, map[string]any{"kind": key["kind"], "key": key["key"], "change": syncState(state, title(name))})
			}
		}
		if len(rows) > 0 {
			blocks = append(blocks, inventoryTable(inventoryLayout{columns: []ViewColumn{{"kind", "Kind", ""}, {"key", "Key", ""}, {"change", "State", ""}}}, rows))
		} else {
			note("No keys are shared yet.")
		}
		if private > 0 {
			note("Not shared: " + countedKeys(private) + ".")
		}
	}
	switch {
	case len(links) == 0:
		note("No provider is linked.")
	case data["complete"] == false:
		note("The vault is locked, so changes were not checked.")
	default:
		note("Compared with the last sync. The provider was not contacted.")
	}
	return cliui.NewDocument(append(blocks, inventoryActionNotes(data)...)...)
}

func unlinkView(data map[string]any) cliui.Document {
	name := text(data["provider"])
	provider := title(name)
	var keys []string
	items, _ := data["items"].([]any)
	for _, value := range items {
		item, _ := value.(map[string]any)
		keys = append(keys, text(item["key"]))
	}
	message := "Stopped sharing " + countedKeys(len(keys)) + " with " + provider + "."
	remote, _ := data["remote"].(map[string]any)
	switch {
	case data["changed"] == false:
		message = provider + " is not linked."
	case remote == nil:
		// Without a remote the record itself was unreadable and went away.
		return cliui.NewDocument(append([]cliui.Block{outcomeHeading("Removed the unreadable record of linked providers."),
			cliui.Fields(cliui.Field{Label: cliui.Literal("Profile"), Value: cliui.Literal(text(data["profile"]))}),
			cliui.Paragraph(cliui.Words("No environment of this profile is linked now. Values in the vault and at the provider were kept.")),
		}, inventoryActionNotes(data)...)...)
	case data["unlinked"] == true:
		message = "Unlinked " + provider + "."
	}
	blocks := []cliui.Block{outcomeHeading(message), syncScope(text(data["profile"]), text(data["env"]), name, remote, false)}
	if len(keys) > 0 {
		blocks = append(blocks, cliui.Paragraph(cliui.Words("No longer shared: "+strings.Join(keys, ", ")+".")))
	}
	if data["changed"] == true {
		blocks = append(blocks, cliui.Paragraph(cliui.Words("Values in the vault and in "+provider+" were kept.")))
	}
	return cliui.NewDocument(blocks...)
}

func countedKeys(count int) string {
	if count == 1 {
		return "1 key"
	}
	return fmt.Sprintf("%d keys", count)
}

// transferView shows a finished pull or push, or its preview. A pull names the
// keys that changed at the provider, a push those that changed in the vault.
func transferView(data map[string]any, push bool) cliui.Document {
	provider, preview := title(text(data["provider"])), data["dry_run"] == true
	var rows []any
	var bothSides, deleted, skipped []string
	shared, removed, unchanged := 0, 0, map[string]int{}
	gone, states := "remote_deleted", []string{"in_sync", "vault_changed", "vault_only", "vault_deleted"}
	if push {
		gone, states = "vault_deleted", []string{"in_sync", "remote_changed", "vault_only", "same_name", "remote_only", "remote_deleted"}
	}
	items, _ := data["items"].([]any)
	for _, value := range items {
		item, _ := value.(map[string]any)
		key, state := text(item["key"]), text(item["state"])
		switch action := text(item["action"]); action {
		case "skip":
			skipped = append(skipped, key+" ("+syncReason(text(item["reason"]), provider)+")")
		case "unchanged":
			switch {
			case state == "same_name" && !push:
				bothSides = append(bothSides, key)
			case state == gone:
				deleted = append(deleted, key)
			default:
				unchanged[state]++
			}
		default:
			if action == "share" {
				shared++
			}
			if action == "delete" {
				removed++
			}
			rows = append(rows, map[string]any{"kind": item["kind"], "key": key, "change": syncState(state, provider), "action": action})
		}
	}

	message, direction, nothing := "Pulled "+countedKeys(len(rows))+" from "+provider+".", "Pull from ", "No changes to values."
	if push {
		message, direction, nothing = "Pushed "+countedKeys(len(rows))+" to "+provider+".", "Push to ", "No changes to "+provider+"."
	}
	columns := []ViewColumn{{"kind", "Kind", ""}, {"key", "Key", ""}, {"action", "Action", ""}}
	switch {
	case preview:
		message = "Preview: " + direction + provider + "."
		columns = []ViewColumn{{"kind", "Kind", ""}, {"key", "Key", ""}, {"change", "State", ""}, {"action", "Action", ""}}
	case len(rows) == 0:
		message = nothing
	case removed > 0:
		message = "Deleted " + countedKeys(removed) + " from " + provider + "."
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
	for _, state := range states {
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
		where, kept := provider, "vault"
		if push {
			where, kept = "vault", provider
		}
		note("Deleted in " + where + ", kept in " + kept + ": " + strings.Join(deleted, ", ") + ".")
	}
	if len(skipped) > 0 {
		label := "Not stored: "
		if push {
			label = "Not pushed: "
		}
		note(label + strings.Join(skipped, ", ") + ".")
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
	column := ViewColumn{"change", "State", ""}
	if items, _ := facts["sync_items"].([]any); len(items) > 0 {
		if first, _ := items[0].(map[string]any); syncReason(text(first["reason"]), provider) != "" {
			column.Label = "Reason"
		}
	}
	rows(facts["sync_items"], []ViewColumn{{"key", "Key", ""}, column}, func(item map[string]any) map[string]any {
		change := syncReason(text(item["reason"]), provider)
		if change == "" {
			change = syncState(text(item["state"]), provider)
		}
		return map[string]any{"key": item["key"], "change": strings.ToUpper(change[:1]) + change[1:]}
	})
	// A long list of finished keys helps less than the ones left to do.
	names := map[string][]string{}
	outcomes, _ := facts["outcomes"].([]any)
	for _, value := range outcomes {
		outcome, _ := value.(map[string]any)
		names[text(outcome["state"])] = append(names[text(outcome["state"])], text(outcome["name"]))
	}
	for _, note := range [][2]string{{"not_pushed", "Not pushed"}, {"not_deleted", "Not deleted"}, {"unknown", "Not confirmed"}} {
		if keys := names[note[0]]; len(keys) > 0 {
			blocks = append(blocks, cliui.Paragraph(cliui.Words(note[1]+": "+strings.Join(keys, ", ")+".")))
		}
	}
	rows(facts["remote_choices"], []ViewColumn{{"name", "Name", ""}, {"project", "Project", ""}, {"envs", "Environments", ""}}, func(item map[string]any) map[string]any {
		envs, _ := stringArray(item["envs"])
		return map[string]any{"name": item["name"], "project": item["project"], "envs": strings.Join(envs, ", ")}
	})
	return blocks
}
