package cli

import (
	"bytes"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"testing"
)

// Check authored output at the source so paths, child output, and user data can
// still contain U+00B7. Diagnostic text can originate outside the CLI package.
func TestCLIOutputSourcesAvoidMiddleDot(t *testing.T) {
	middleDot := regexp.MustCompile(`(?i)\x{00b7}|\\u00b7|\\u000000b7|\\xc2\\xb7`)
	repository := os.DirFS("../..")
	for _, root := range []string{"cmd/devtools", "internal", "scripts/install.sh", "scripts/install.ps1"} {
		err := fs.WalkDir(repository, root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "testdata" {
					return fs.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(name, "_test.go") {
				return nil
			}
			switch path.Ext(name) {
			case ".go", ".json", ".sh", ".ps1", ".zsh", ".fish":
			default:
				return nil
			}
			content, err := fs.ReadFile(repository, name)
			if err != nil {
				return err
			}
			if match := middleDot.FindIndex(content); match != nil {
				t.Errorf("%s:%d: U+00B7 is reserved for user data. Use a label, spacing, or parentheses in CLI output.", name, 1+bytes.Count(content[:match[0]], []byte{'\n'}))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
