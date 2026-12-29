package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/protocol"
)

func previewAction(t *testing.T, value map[string]any) protocol.Remedy {
	t.Helper()
	b, e := json.Marshal(value["next_actions"])
	if e != nil {
		t.Fatal(e)
	}
	var actions []protocol.Remedy
	if e := json.Unmarshal(b, &actions); e != nil || len(actions) != 1 {
		t.Fatal(string(b), e)
	}
	return actions[0]
}

func TestPreviewReadyArgvAppliesExactChildAndRoot(t *testing.T) {
	a := testApp(t)
	projectDir, root := privateTempDir(t), privateTempDir(t)
	t.Chdir(projectDir)
	if e := os.WriteFile("devtools.toml", []byte("profile='app-a'\n"), 0600); e != nil {
		t.Fatal(e)
	}
	child := []string{"/bin/echo", "public message", "--isolated-root", "literal child argument"}
	args := append([]string{"--isolated-root", root, "command", "add", "web", "--dry-run", "--"}, child...)
	preview := outputData(t, a, args)
	action := previewAction(t, preview)
	if action.State != "ready" || a.ResolveAction(action.Argv) != nil {
		t.Fatal(action)
	}
	applied := outputData(t, a, action.Argv[1:])
	if preview["candidate_digest"] != applied["candidate_digest"] || applied["changed"] != true {
		t.Fatal(preview, applied)
	}
	command := outputData(t, a, []string{"--isolated-root", root, "command", "inspect", "web"})["item"].(map[string]any)
	want := []any{}
	for _, v := range child {
		want = append(want, v)
	}
	if !reflect.DeepEqual(command["exec"], want) {
		t.Fatal("emitted apply changed the child command", command)
	}
}

func TestPreviewFileChangeRequiresNewReviewBeforeWrite(t *testing.T) {
	for _, whole := range []bool{false, true} {
		a := testApp(t)
		root := privateTempDir(t)
		t.Chdir(root)
		if e := os.WriteFile("devtools.toml", []byte("profile='app-a'\n"), 0600); e != nil {
			t.Fatal(e)
		}
		file := filepath.Join(root, "input.json")
		if e := os.WriteFile(file, []byte(`{"version":"24.x"}`), 0600); e != nil {
			t.Fatal(e)
		}
		args, want := []string{"config", "tool", "add", "node", "--file", file, "--dry-run"}, []string{`"code":"config_revision_conflict"`, `"reason":"preview_changed"`}
		if whole {
			args = append(args, "--revision", outputData(t, a, []string{"config", "inspect"})["revision"].(string))
			want = []string{`"code":"preview_changed"`}
		}
		action := previewAction(t, outputData(t, a, args))
		if action.State != "ready" {
			t.Fatal(action)
		}
		before, _ := os.ReadFile("devtools.toml")
		if e := os.WriteFile(file, []byte(`{"version":"26.x"}`), 0600); e != nil {
			t.Fatal(e)
		}
		code, out, diagnostic := invoke(t, a, "", action.Argv[1:]...)
		after, _ := os.ReadFile("devtools.toml")
		if code != 3 || out != "" || string(before) != string(after) {
			t.Fatal(whole, code, out, diagnostic)
		}
		for _, text := range want {
			if !strings.Contains(diagnostic, text) {
				t.Fatal(whole, diagnostic)
			}
		}
	}
}

func TestPreviewActionKeepsIndependentEditsUnlessWholeRevisionWasChosen(t *testing.T) {
	declaration := func(data map[string]any) string {
		return data["edit_tokens"].(map[string]any)["commands"].(map[string]any)["web"].(string)
	}
	token := func(data map[string]any) string { return data["edit_token"].(string) }
	for _, target := range []struct {
		name                       string
		inspect, edit, independent []string
		token                      func(map[string]any) string
		conflict                   string
	}{
		{"command", []string{"config", "inspect"}, []string{"command", "rename", "web", "site"}, []string{"command", "add", "api", "--", "/bin/echo", "api"}, declaration, "config_revision_conflict"},
		{"bundle", []string{"values", "revision", "--bundle", "web"}, []string{"bundle", "set", "web", "--key", "A"}, []string{"var", "set", "B", "--value", "2"}, token, "revision_conflict"},
	} {
		for _, condition := range []string{"", "--if-match", "--revision"} {
			t.Run(target.name+condition, func(t *testing.T) {
				a := testApp(t)
				t.Chdir(privateTempDir(t))
				if e := os.WriteFile("devtools.toml", []byte("profile='app-a'\n[commands.web]\nexec=['/bin/echo']\n"), 0600); e != nil {
					t.Fatal(e)
				}
				outputData(t, a, []string{"var", "set", "A", "--value", "1"})
				current := outputData(t, a, target.inspect)
				args := append(append([]string{}, target.edit...), "--dry-run")
				switch condition {
				case "--if-match":
					args = append(args, condition, target.token(current))
				case "--revision":
					args = append(args, condition, current["revision"].(string))
				}
				preview := outputData(t, a, args)
				action := previewAction(t, preview)
				if action.State != "ready" || a.ResolveAction(action.Argv) != nil {
					t.Fatal(action)
				}
				outputData(t, a, target.independent)
				code, out, diagnostic := invoke(t, a, "", action.Argv[1:]...)
				if condition == "--revision" {
					if code != 3 || out != "" || !strings.Contains(diagnostic, `"code":"`+target.conflict+`"`) {
						t.Fatal(code, out, diagnostic)
					}
					return
				}
				if code != 0 || !strings.Contains(strings.Join(action.Argv, " "), "--if-match "+preview["apply_token"].(string)) {
					t.Fatal(action.Argv, code, out, diagnostic)
				}
			})
		}
	}
}

func TestPreviewStdinHasAcquisitionStepWithoutBodyOrFakeApply(t *testing.T) {
	a := testApp(t)
	t.Chdir(privateTempDir(t))
	if e := os.WriteFile("devtools.toml", []byte("profile='app-a'\n"), 0600); e != nil {
		t.Fatal(e)
	}
	code, out, diagnostic := invoke(t, a, `{"exec":["PRIVATE-INPUT-CANARY"]}`, "command", "add", "web", "--stdin", "--dry-run")
	if code != 0 {
		t.Fatal(out, diagnostic)
	}
	var result struct{ Data map[string]any }
	if e := json.Unmarshal([]byte(out), &result); e != nil {
		t.Fatal(e)
	}
	action := previewAction(t, result.Data)
	if action.State != "needs_input" || len(action.Argv) != 0 || len(action.Inputs) == 0 || len(action.InputSteps) == 0 || strings.Contains(out, "PRIVATE-INPUT-CANARY") || strings.Contains(out, "PROGRAM") {
		t.Fatal(out)
	}
	for _, step := range action.InputSteps {
		if step.State != "ready" || a.ResolveAction(step.Argv) != nil {
			t.Fatal(step)
		}
	}
	if _, e := os.Stat(filepath.Join(".", "private-input.json")); !os.IsNotExist(e) {
		t.Fatal("unexpected persisted input")
	}
}
