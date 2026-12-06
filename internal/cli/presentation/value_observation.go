package presentation

import "github.com/jinyongp/devtools/internal/cliui"

func valueObservationProblem(observation map[string]any) []cliui.Block {
	var prefix string
	var role cliui.Role
	switch observation["state"] {
	case "verification_pending":
		prefix, role = "Value verification pending.", cliui.Warning
	case "failed":
		prefix, role = "Value inspection failed.", cliui.Failure
	default:
		return nil
	}
	reason := text(observation["reason"])
	message := map[string]string{
		"vault_locked": "The vault is locked.", "lock_pending": "The vault lock is still pending.",
		"key_missing": "The local protection key is missing.", "key_backend_unavailable": "The key backend is unavailable.",
		"key_access_denied": "Access to the protection key was denied.", "key_interaction_required": "The key backend needs user interaction.",
		"key_backend_locked": "The key backend is locked.", "key_session_protocol_mismatch": "The key session needs a compatible version.",
		"vault_recovery_required": "The vault needs recovery.",
	}[reason]
	if message == "" && reason != "" {
		message = title(reason) + "."
	}
	spans := []cliui.Span{{Text: prefix, Role: role}}
	if message != "" {
		spans = append(spans, cliui.Span{Text: " " + message})
	}
	return append([]cliui.Block{cliui.Paragraph(cliui.Text{Spans: spans, Flow: cliui.Prose})}, observationDiagnosticBlocks(observation["diagnostic"])...)
}

func valueInspectionView(data map[string]any) cliui.Document {
	observation, _ := data["values"].(map[string]any)
	blocks := []cliui.Block{cliui.Heading(cliui.Literal("Value inputs"), 1)}
	blocks = append(blocks, valueObservationProblem(observation)...)
	blocks = append(blocks, scope(data, map[string]bool{})...)
	current, _ := observation["current"].(map[string]any)
	slots, known := current["slots"].([]any)
	if !known {
		if observation["state"] == "unknown" {
			blocks = append(blocks, cliui.Paragraph(cliui.Literal("The current value selection could not be verified.")))
		}
		return cliui.NewDocument(blocks...)
	}
	if len(slots) == 0 {
		return cliui.NewDocument(append(blocks, cliui.Paragraph(cliui.Literal("No value keys selected.")))...)
	}
	rows := make([]cliui.Row, 0, len(slots))
	for _, value := range slots {
		slot, _ := value.(map[string]any)
		kind := text(slot["kind"])
		if kind == "" {
			kind = "Unknown"
		}
		source := text(slot["env"])
		if source == "" {
			source = "Common"
		}
		rows = append(rows, cliui.Row{Cells: []cliui.Text{display(slot["name"]), cliui.Literal(kind), cliui.Literal(source)}})
	}
	table, _ := cliui.Table([]cliui.Column{{Label: cliui.Literal("Key")}, {Label: cliui.Literal("Kind")}, {Label: cliui.Literal("Source")}}, rows)
	blocks = append(blocks, table)
	if current["integrity_verified"] == false {
		blocks = append(blocks, cliui.Paragraph(cliui.Literal("Storage integrity was not checked.")))
	}
	return cliui.NewDocument(blocks...)
}
