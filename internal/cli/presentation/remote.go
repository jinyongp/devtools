package presentation

import (
	"fmt"
	"strings"

	"github.com/jinyongp/devtools/internal/cliui"
)

// aboutRemote reports a failure of a command on another computer. Its message
// tells everything about what happened and where.
func aboutRemote(code string, facts map[string]any) bool {
	return strings.HasPrefix(code, "remote_") || code == "canceled" && text(facts["remote_host"]) != "" || facts["remote_runs"] != nil
}

// remoteFacts shows what stayed as it is here, and the commands to choose from.
func remoteFacts(facts map[string]any) []cliui.Block {
	blocks, rows := []cliui.Block{}, []any{}
	host := text(facts["remote_host"])
	kept, _ := facts["remote_kept"].([]any)
	for _, value := range kept {
		item, _ := value.(map[string]any)
		state := map[string]string{
			"deleted_file":   "deleted on " + host,
			"head":           "another branch or commit on " + host,
			"index":          "other staged changes on " + host,
			"left_file":      "only on " + host + ", this computer cannot hold the name next to the others",
			"left_reference": "only on " + host + ", this computer cannot hold the name next to the others",
		}[text(item["kind"])]
		if state == "" {
			state = text(item["saved"])
		}
		rows = append(rows, map[string]any{"name": shortReference(text(item["name"])), "saved": state})
	}
	if len(rows) > 0 {
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: []ViewColumn{{"name", "Kept here", ""}, {"saved", "From " + host, ""}}}, rows))
	}
	if runs, _ := facts["remote_runs"].([]any); len(runs) > 0 {
		blocks = append(blocks, inventoryTable(inventoryLayout{columns: []ViewColumn{{"id", "ID", ""}, {"command", "Command", ""}, {"host", "Host", ""}, {"started_at", "Started", "time"}}}, runs))
	}
	return blocks
}

// shortReference names a branch or tag like Git does in its messages.
func shortReference(name string) string {
	for prefix, kind := range map[string]string{"refs/heads/": "branch ", "refs/tags/": "tag "} {
		if short, found := strings.CutPrefix(name, prefix); found {
			return kind + short
		}
	}
	if name == "HEAD" || strings.HasPrefix(name, "HEAD in ") {
		return "current branch" + strings.TrimPrefix(name, "HEAD")
	}
	return name
}

// remoteCheckView shows which hosts can run commands.
func remoteCheckView(data map[string]any) cliui.Document {
	columns := []cliui.Column{}
	for _, label := range []string{"Host", "State", "System", "Git", "Connect"} {
		columns = append(columns, cliui.Column{Label: cliui.Literal(label)})
	}
	items, _ := data["items"].([]any)
	rows, notes := []cliui.Row{}, []string{}
	for _, value := range items {
		item, _ := value.(map[string]any)
		name, state := text(item["name"]), cliui.Styled("Ready", cliui.Success)
		system, git, connect := "", text(item["git"]), ""
		if item["state"] == "not_set" {
			state = cliui.Styled("Not set up", cliui.Warning)
			notes = append(notes, fmt.Sprintf("Set %s to a host, user@host or an alias of ~/.ssh/config to use %s.", text(item["host_env"]), name))
		} else {
			system, connect = text(item["os"])+"/"+text(item["arch"]), fmt.Sprintf("%v ms", item["connect_ms"])
		}
		if problem := text(item["git_problem"]); problem != "" {
			git = "no"
			notes = append(notes, fmt.Sprintf("%s on %s. Files are sent, but no commits, tags or staged changes.", problem, name))
		}
		rows = append(rows, cliui.Row{Cells: []cliui.Text{cliui.Literal(name), state, cliui.Literal(system), cliui.Literal(git), cliui.Literal(connect)}})
		if item["survives_disconnect"] == false {
			notes = append(notes, fmt.Sprintf("%s ends commands when the connection breaks, because systemd there uses KillUserProcesses=yes.", name))
		}
		if omitted, _ := stringArray(item["omitted_variables"]); len(omitted) > 0 {
			notes = append(notes, fmt.Sprintf("Not sent to %s, because their paths do not exist there: %s.", name, strings.Join(omitted, ", ")))
		}
	}
	table, _ := cliui.CompactTable(columns, rows)
	blocks := []cliui.Block{table}
	for _, note := range notes {
		blocks = append(blocks, cliui.Paragraph(cliui.Words(note)))
	}
	return cliui.NewDocument(blocks...)
}

func remoteStopView(data map[string]any) cliui.Document {
	item, _ := data["item"].(map[string]any)
	message := fmt.Sprintf("Stopped %s on %s. Its result was dropped.", text(item["command"]), text(item["host"]))
	if data["changed"] == false {
		message = fmt.Sprintf("%s no longer ran on %s. Its result was dropped.", text(item["command"]), text(item["host"]))
	}
	return cliui.NewDocument(cliui.Paragraph(cliui.Words(message)))
}
