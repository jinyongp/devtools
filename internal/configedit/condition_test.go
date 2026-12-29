package configedit

import (
	"context"
	"testing"
)

func previewEdit(t *testing.T, path string, ops ...Operation) Input {
	t.Helper()
	result, e := Evaluate(context.Background(), path, Input{DryRun: true, Operations: ops})
	if e != nil {
		t.Fatal(e, e.Details)
	}
	token := result.(Result).ApplyToken
	if token == "" {
		t.Fatal("missing preview condition")
	}
	return Input{Operations: ops, IfMatch: token}
}

func TestScopedDeclarationAndReferenceConditions(t *testing.T) {
	text := "profile='app'\n[tools.node]\nversion='1.0.0'\n[presets.web]\ntools=['node']\n[commands.a]\nexec=['node','a']\nrequires=['web']\n[commands.b]\nexec=['b']\n"
	path, rev := fixture(t, text)
	other, _ := fixture(t, text)
	ctx := context.Background()
	view, e := Inspect(path)
	if e != nil {
		t.Fatal(e)
	}
	tokens := view["edit_tokens"].(map[string]map[string]string)
	a := Operation{Op: "command.update", Name: "a", Value: map[string]any{"exec": []any{"node", "next"}}}
	edit(t, path, rev, false, Operation{Op: "command.update", Name: "b", Value: map[string]any{"exec": []any{"independent"}}})
	input := Input{IfMatch: tokens["commands"]["a"], Operations: []Operation{a}}
	if _, e := Evaluate(ctx, other, input); e == nil || e.Code != "config_revision_conflict" {
		t.Fatal("cross-file token", e)
	}
	out, e := Evaluate(ctx, path, input)
	if e != nil {
		t.Fatal("unrelated command", e)
	}
	if _, e := Evaluate(ctx, path, input); e == nil || e.Code != "config_revision_conflict" {
		t.Fatal("stale declaration", e)
	}
	a.Value["exec"] = []any{"node", "last"}
	in := previewEdit(t, path, a)
	edit(t, path, out.(Result).Revision, false, Operation{Op: "tool.update", Name: "node", Value: map[string]any{"version": "2.0.0"}})
	if _, e := Evaluate(ctx, path, in); e == nil || e.Code != "config_revision_conflict" {
		t.Fatal("changed inherited tool", e)
	}
}

func TestConfigurationPreviewBindsFieldsAndInput(t *testing.T) {
	path, rev := fixture(t, "profile='app'\n[commands.a]\nexec=['a']\n")
	a := Operation{Op: "command.update", Name: "a", Value: map[string]any{"exec": []any{"new"}}}
	in := previewEdit(t, path, a)
	edit(t, path, rev, false, Operation{Op: "command.update", Name: "a", Value: map[string]any{"output": "auto"}})
	if _, e := Evaluate(context.Background(), path, in); e != nil {
		t.Fatal("disjoint fields", e)
	}
	in = previewEdit(t, path, a)
	a.Value["exec"] = []any{"substitution"}
	if _, e := Evaluate(context.Background(), path, in); e == nil || e.Code != "config_revision_conflict" {
		t.Fatal("changed input", e)
	}
}
