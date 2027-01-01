package foldersync

import (
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// traits tell which different names a file system treats as the same one.
type traits struct {
	FoldCase, FoldForm bool
	// TextOnly file systems reject names that are not valid UTF-8.
	TextOnly bool
}

// probe asks the file system of a private directory.
func probe(directory string) (traits, error) {
	base := filepath.Join(directory, "probe")
	if err := os.Mkdir(base, 0700); err != nil {
		return traits{}, err
	}
	defer removeAll(base)
	create := func(name string) error { return os.WriteFile(filepath.Join(base, name), nil, 0600) }
	// The same letter in its composed and its decomposed form.
	if err := create("case"); err != nil {
		return traits{}, err
	}
	if err := create("\u00e9"); err != nil {
		return traits{}, err
	}
	return traits{
		FoldCase: exists(filepath.Join(base, "CASE")),
		FoldForm: exists(filepath.Join(base, "e\u0301")),
		TextOnly: create("\xff") != nil,
	}, nil
}

// unsupported returns the paths that the file system cannot hold next to each
// other or at all.
func (t traits) unsupported(lists ...Entries) []string {
	if t == (traits{}) {
		return nil
	}
	result := []string{}
	seen := map[string]string{}
	fold := cases.Fold()
	for _, e := range slices.Concat(lists...) {
		if t.TextOnly && !utf8.ValidString(e.Path) {
			result = append(result, e.Path)
			continue
		}
		key := e.Path
		if t.FoldForm {
			key = norm.NFD.String(key)
		}
		if t.FoldCase {
			key = fold.String(key)
		}
		if other, taken := seen[key]; taken && other != e.Path {
			result = append(result, other, e.Path)
			continue
		}
		seen[key] = e.Path
	}
	return result
}
