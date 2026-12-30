//go:build !windows

package cli

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/cli/presentation"
)

// Every command that writes says what stopped it and where to look, instead of
// only naming the store it could not use.
func TestCommandsNameARefusedStorageLocation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires native permission enforcement")
	}
	app := testApp(t)
	for _, variable := range presentation.AgentVariables {
		t.Setenv(variable, "")
	}
	t.Chdir(privateTempDir(t))
	if err := os.WriteFile("devtools.toml", []byte("profile='app'\n[ports.web]\nrange=[45101, 45199]\n[commands.web]\nexec=['sleep','30']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	outputData(t, app, []string{"var", "set", "MODE", "--value", "one"})
	outputData(t, app, []string{"task", "add", "--title", "First"})
	store, condition := app.serviceStore()
	if condition != nil {
		t.Fatal(condition)
	}
	directories := []string{}
	if err := filepath.WalkDir(store.Data, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			directories = append(directories, path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, path := range directories {
			_ = os.Chmod(path, 0700)
		}
	})
	for i := len(directories) - 1; i >= 0; i-- {
		if err := os.Chmod(directories[i], 0500); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"var", "set", "MODE", "--value", "two"},
		{"env", "create", "stage"},
		{"task", "add", "--title", "Second"},
		{"port", "allocate", "web"},
		{"process", "start", "web"},
		{"proxy", "ca", "init"},
	} {
		name := strings.Join(args, " ")
		code, _, stderr := invoke(t, app, "", append([]string{"--format", "text"}, args...)...)
		words := strings.Join(strings.Fields(stderr), " ")
		if code == 0 || !strings.Contains(words, "Access was denied.") || !strings.Contains(words, "devtools doctor --storage") {
			t.Errorf("%s: exit %d\n%s", name, code, stderr)
		}
		_, _, stderr = invoke(t, app, "", append([]string{"--format", "json"}, args...)...)
		var response struct {
			Error struct {
				Details struct {
					Reason, Retry, Effects string
				}
			}
		}
		if err := json.Unmarshal([]byte(stderr), &response); err != nil || response.Error.Details.Reason != "access_denied" || response.Error.Details.Retry != "after_dependency_change" || response.Error.Details.Effects != "none" {
			t.Errorf("%s: %v %s", name, err, stderr)
		}
	}
	// Reading what is already stored still works, so the guidance is reachable.
	for _, args := range [][]string{{"var", "get", "MODE"}, {"task", "list"}, {"doctor", "--storage"}} {
		if code, _, stderr := invoke(t, app, "", args...); code != 0 {
			t.Errorf("%v: exit %d\n%s", args, code, stderr)
		}
	}
}
