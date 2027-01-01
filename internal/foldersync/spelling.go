package foldersync

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// spelling finds the names that a file system stores. One that ignores case or
// Unicode form also finds a path under another spelling.
type spelling struct {
	folder string
	// names caches the content of directories, sorted.
	names map[string][]string
}

func newSpelling(folder string) *spelling {
	return &spelling{folder: folder, names: map[string][]string{}}
}

// exact reports whether a path exists with the same spelling in every part.
func (s *spelling) exact(path string) bool {
	return path == "" || s.of(path) == path && s.exact(parent(path))
}

// of returns an existing path with its last element as it is stored, and ""
// when nothing exists. The caller checks the directories above. A path that
// cannot be read counts as existing, so that nobody takes it for deleted.
func (s *spelling) of(path string) string {
	directory := parent(path)
	full := filepath.Join(s.folder, filepath.FromSlash(path))
	name := path[len(directory):]
	if directory != "" {
		name = name[1:]
	}
	if _, known := slices.BinarySearch(s.names[directory], name); known && exists(full) {
		return path
	}
	info, err := os.Lstat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		return path
	}
	children, err := os.ReadDir(filepath.Dir(full))
	if err != nil {
		return path
	}
	names := make([]string, len(children))
	for i, child := range children {
		names[i] = child.Name()
	}
	s.names[directory] = names
	if _, found := slices.BinarySearch(names, name); found {
		return path
	}
	for _, child := range children {
		if other, err := child.Info(); err == nil && os.SameFile(info, other) {
			return joined(directory, child.Name())
		}
	}
	return path
}
