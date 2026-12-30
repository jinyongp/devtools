package prompt

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The question layer stays reusable: it knows no command, protocol or store.
// docs/cli-presentation-plan.md describes the same boundaries.
func TestQuestionLayersImportOnlyLowerLayers(t *testing.T) {
	const module = "github.com/jinyongp/devtools/internal/"
	allowed := map[string][]string{
		"terminal": nil,
		"cliui":    {"progress"},
		"prompt":   {"cliui", "progress", "terminal"},
	}
	for name, permitted := range allowed {
		files, err := filepath.Glob(filepath.Join("..", name, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no sources for %s: %v", name, err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			source, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range source.Imports {
				path, _ := strconv.Unquote(item.Path.Value)
				if local, ok := strings.CutPrefix(path, module); ok && !slices.Contains(permitted, local) {
					t.Errorf("%s must not import internal/%s", filepath.Base(file), local)
				}
			}
		}
	}
}
