package configedit

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/project"
)

func TestRemoteSettingsCanBeEdited(t *testing.T) {
	path, revision := fixture(t, "profile = \"app\"\n\n[commands.build]\nexec = [\"make\"]\n")
	places := func() []string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		doc, failure := project.ParseDocument(data, path, "")
		if failure != nil {
			t.Fatalf("%v\n%s", failure, data)
		}
		return doc.Context.Places(doc.Context.Commands["build"])
	}
	change := func(want []string, operations ...Operation) {
		t.Helper()
		revision = edit(t, path, revision, false, operations...).Revision
		if got := places(); !slices.Equal(got, want) {
			t.Fatalf("places: %v, want %v", got, want)
		}
	}
	builder, mac := map[string]any{"host_env": "BUILDER_HOST"}, map[string]any{"host_env": "MAC_HOST"}
	change([]string{"builder", "local"}, Operation{Op: "project.update", Value: map[string]any{"remote": map[string]any{
		"run_on": []any{"builder", "local"}, "exclude": []any{}, "hosts": map[string]any{"builder": builder},
	}}})
	change([]string{"builder", "local"}, Operation{Op: "project.update", Value: map[string]any{"remote": map[string]any{"hosts": map[string]any{"mac": mac}}}})
	change([]string{"mac"}, Operation{Op: "command.update", Name: "build", Value: map[string]any{"run_on": []any{"mac"}, "outputs": []any{"dist/"}}})
	// A host that a command needs stays.
	remove := Input{Revision: revision, Operations: []Operation{{Op: "project.update", Value: map[string]any{"remote": map[string]any{"hosts": map[string]any{"mac": nil}}}}}}
	if _, failure := Evaluate(context.Background(), path, remove); failure == nil {
		t.Fatal("a host that is in use was removed")
	}
	change([]string{"builder", "local"}, Operation{Op: "command.update", Name: "build", Value: map[string]any{"run_on": nil}})
	change([]string{"local"}, Operation{Op: "project.update", Value: map[string]any{"remote": nil}})
	if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), "remote") || !strings.Contains(string(data), "dist/") {
		t.Fatalf("after clearing: %v\n%s", err, data)
	}
}

// Where a command runs can change with the hosts, so a token for the command
// stops working.
func TestCommandsDependOnTheRemoteSettings(t *testing.T) {
	path, revision := fixture(t, "profile = \"app\"\n[commands.build]\nexec = [\"make\"]\n")
	view, failure := Inspect(path)
	if failure != nil {
		t.Fatal(failure)
	}
	token := view["edit_tokens"].(map[string]map[string]string)["commands"]["build"]
	edit(t, path, revision, false, Operation{Op: "project.update", Value: map[string]any{"remote": map[string]any{
		"run_on": []any{"builder"}, "hosts": map[string]any{"builder": map[string]any{"host_env": "BUILDER_HOST"}},
	}}})
	input := Input{IfMatch: token, Operations: []Operation{{Op: "command.update", Name: "build", Value: map[string]any{"exec": []any{"make", "all"}}}}}
	if _, failure := Evaluate(context.Background(), path, input); failure == nil || failure.Code != "config_revision_conflict" {
		t.Fatal("the old token still works", failure)
	}
}
