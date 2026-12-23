package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestDockerModeGuidance checks that the host binary refuses Compose targets
// before any effect and names one command that reaches the same project.
func TestDockerModeGuidance(t *testing.T) {
	app := testApp(t)
	root := privateTempDir(t)
	config := `profile = "app"

[proxies.api]
host = "api.${profile}.localhost"
compose = { service = "api", port = 3000 }

[commands.api]
compose = { service = "api" }
bind = { PUBLIC_URL = { proxy = "api" } }

[commands.test]
compose = { service = "tools" }
exec = ["pnpm", "test"]

[commands.web]
exec = ` + fixtureExec(t, "true") + `
`
	if err := os.WriteFile(filepath.Join(root, "devtools.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	type remedy struct {
		Argv   []string `json:"argv"`
		Effect string   `json:"effect"`
		State  string   `json:"state"`
	}
	refused := func(args ...string) (string, remedy) {
		t.Helper()
		code, out, diagnostic := invoke(t, app, "", append([]string{"--format", "json"}, args...)...)
		var envelope struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
				Details struct {
					Reason   string   `json:"reason"`
					Effects  string   `json:"effects"`
					Remedies []remedy `json:"remedies"`
				} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(out+diagnostic), &envelope); err != nil {
			t.Fatalf("%v: %d %s %s", args, code, out, diagnostic)
		}
		e := envelope.Error
		if code != 3 || e.Code != "docker_mode_required" || e.Details.Reason != "docker_mode" || e.Details.Effects != "none" || len(e.Details.Remedies) != 1 || e.Details.Remedies[0].State != "manual" {
			t.Fatalf("%v: %d %s %s", args, code, out, diagnostic)
		}
		return e.Message, e.Details.Remedies[0]
	}
	prefix := []string{"docker", "compose", "exec", "devtools", "dvt"}

	// Options precede the name because run hands later words to the program,
	// which the devtools service refuses: the guidance leaves them out.
	if message, r := refused("run", "--env", "local", "test", "--watch"); !slices.Equal(r.Argv, append(prefix, "run", "--env=local", "test")) || r.Effect != "system_write" || !strings.Contains(message, "does not take arguments after the name") {
		t.Fatalf("run guidance: %s %+v", message, r)
	}
	// A mixed batch names only the Compose targets and leaves the host one.
	message, r := refused("project", "up", "web", "api")
	if !slices.Equal(r.Argv, append(prefix, "project", "up", "api")) || !strings.Contains(message, "Run web on the host separately.") {
		t.Fatalf("mixed guidance: %s %+v", message, r)
	}
	// Compose searches upward from a subdirectory, so -p and a directory stay out.
	sub := filepath.Join(root, "src")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	if _, r := refused("project", "status", "api"); !slices.Equal(r.Argv, append(prefix, "project", "status", "api")) || r.Effect != "read" {
		t.Fatalf("subdirectory guidance: %+v", r)
	}
	// --dir selects a checkout Compose cannot find from here; name it.
	t.Chdir(privateTempDir(t))
	directory := []string{"docker", "compose", "--project-directory", root, "exec", "devtools", "dvt"}
	if _, r := refused("process", "start", "api", "--dir", root); !slices.Equal(r.Argv, append(directory, "project", "up", "api")) {
		t.Fatalf("--dir guidance: %+v", r)
	}
	// The refusal had no effect, so no start attempt joins the host history.
	if data := outputData(t, app, []string{"process", "list", "--view", "history", "--dir", root}); len(data["items"].([]any)) != 0 {
		t.Fatalf("refused start left a record: %v", data["items"])
	}
	if _, r := refused("doctor", "test", "--dir", root); !slices.Equal(r.Argv, append(directory, "docker", "serve", "check")) || r.Effect != "read" {
		t.Fatalf("doctor guidance: %+v", r)
	}

	// Without names, doctor checks host commands only and names the rest once.
	data := outputData(t, app, []string{"doctor", "--dir", root})
	summary := data["summary"].(map[string]any)
	if !slices.Equal(anyStrings(data["selection"]), []string{"web"}) || summary["commands"] != float64(1) {
		t.Fatalf("doctor host verdict: %v %v", data["selection"], summary)
	}
	found := false
	for _, value := range data["checks"].([]any) {
		check := value.(map[string]any)
		if check["reason"] != "docker_mode" {
			continue
		}
		remedies := check["remedies"].([]any)
		argv := anyStrings(remedies[0].(map[string]any)["argv"])
		if found || check["required"] != false || len(remedies) != 1 || !slices.Equal(argv, append(directory, "docker", "serve", "check")) {
			t.Fatalf("doctor Compose check: %v", check)
		}
		found = true
	}
	if !found {
		t.Fatalf("doctor omitted Compose targets: %v", data["checks"])
	}

	// --new-volume names a Docker mode volume; the host has none to replace.
	t.Chdir(root)
	if code, out, diagnostic := invoke(t, app, "", "--format", "json", "project", "up", "web", "--new-volume", "data"); code != 2 || !strings.Contains(out+diagnostic, "--new-volume applies only inside") {
		t.Fatalf("host --new-volume: %d %s %s", code, out, diagnostic)
	}

	// Inside the image, a host command is refused before the control channel
	// is reached, with the host command that runs it.
	t.Setenv(dockerModeEnv, "1")
	for args, want := range map[string][]string{"project up web api": {"devtools", "project", "up", "web"}, "run web": {"devtools", "run", "web"}} {
		args := strings.Fields(args)
		code, out, diagnostic := invoke(t, app, "", append([]string{"--format", "json"}, args...)...)
		var envelope struct {
			Error struct {
				Code    string `json:"code"`
				Details struct {
					Remedies []remedy `json:"remedies"`
				} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(out+diagnostic), &envelope); err != nil || code != 3 || envelope.Error.Code != "host_command_in_docker_mode" ||
			len(envelope.Error.Details.Remedies) != 1 || !slices.Equal(envelope.Error.Details.Remedies[0].Argv, want) {
			t.Fatalf("%v in Docker mode: %d %s %s", args, code, out, diagnostic)
		}
	}
}
