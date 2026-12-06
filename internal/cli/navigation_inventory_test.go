package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/cli/presentation"
)

func TestNavigationInventoryCoversRegistry(t *testing.T) {
	b, err := os.ReadFile("../../docs/cli-navigation-inventory.md")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	kind := ""
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "```navigation-") {
			kind = strings.TrimPrefix(line, "```navigation-")
			continue
		}
		if line == "```" {
			kind = ""
			continue
		}
		if kind == "" || line == "" {
			continue
		}
		if previous := seen[line]; previous != "" {
			t.Errorf("duplicate command %q in %s and %s", line, previous, kind)
		}
		seen[line] = kind
	}
	app := New("test", "test")
	for _, command := range app.commands {
		kind := seen[command.Name]
		if kind == "" {
			t.Errorf("unclassified command %q", command.Name)
		}
		if (kind == "collection") != (command.Collection != nil) {
			t.Errorf("collection registration disagrees with inventory for %q", command.Name)
		}
		if kind == "collection" && presentation.DefinitionFor(command.Name).Family != "list" {
			t.Errorf("collection %q needs the common list view", command.Name)
		}
		delete(seen, command.Name)
	}
	for name := range seen {
		t.Errorf("inventory names unregistered command %q", name)
	}
}
