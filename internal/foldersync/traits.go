package foldersync

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jinyongp/devtools/internal/platformfs"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// traits tell which different names a file system treats as the same one.
type traits struct {
	FoldCase, FoldForm bool
	// TextOnly file systems reject names that are not valid UTF-8.
	TextOnly bool
	// WindowsNames is set where Windows refuses some names, and takes others for
	// something else without a word.
	WindowsNames bool
	// NoLinks is set when this user cannot create links. Windows allows that to
	// administrators, and to others in its Developer Mode.
	NoLinks bool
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

		WindowsNames: runtime.GOOS == "windows",
		NoLinks:      os.Symlink("case", filepath.Join(base, "link")) != nil,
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
		if t.TextOnly && !utf8.ValidString(e.Path) || t.WindowsNames && refusedByWindows(e) {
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

// refusedByWindows reports an entry that Windows cannot hold as it is.
func refusedByWindows(e Entry) bool {
	name := e.Path[strings.LastIndexByte(e.Path, '/')+1:]
	return strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || strings.ContainsRune(`<>:"\|?*`, r) }) ||
		strings.TrimRight(name, " .") != name ||
		// Windows 11 allows those with an extension.
		!strings.Contains(name, ".") && platformfs.IsDevice(name) ||
		e.Kind == Link && strings.Contains(e.Target, `\`)
}

// links returns the paths of all links when there cannot be any.
func (t traits) links(lists ...Entries) []string {
	result := []string{}
	for _, e := range slices.Concat(lists...) {
		if t.NoLinks && e.Kind == Link {
			result = append(result, e.Path)
		}
	}
	return result
}

// readLink returns the text of a link. Windows stores other separators.
func readLink(path string) (string, error) {
	target, err := os.Readlink(path)
	return filepath.ToSlash(target), err
}
