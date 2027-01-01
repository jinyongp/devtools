package foldersync

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/gitignore"
)

// Rules select the files to send. The remote side receives the same rules to
// find what a command changed.
type Rules struct {
	// Exclude holds the patterns of remote.exclude. They apply below
	// ExcludeRoot to every file, whether Git tracks it or not. It is nil when
	// the project does not say what to leave out.
	Exclude     []string
	ExcludeRoot string
	// Repositories are the Git repositories in the folder. A .git entry that is
	// not listed starts a repository with its .gitignore files only.
	Repositories []Repository
	// Tracked lists files that Git manages although one of its patterns matches.
	Tracked []string
}

// Repository is a Git repository at Root, "" for the folder itself.
type Repository struct {
	Root string
	// Patterns are those outside the working tree, the least specific first:
	// core.excludesFile and then info/exclude.
	Patterns   []byte
	IgnoreCase bool
}

// ErrExcludeMissing reports a folder without Git whose project does not say
// what to leave out. Sending all of it could include credentials.
var ErrExcludeMissing = errors.New("the files to leave out are unknown")

// check finds out whether the rules can decide about the folder.
func (r Rules) check(folder string) error {
	if r.Exclude != nil || exists(filepath.Join(folder, ".git")) || slices.ContainsFunc(r.Repositories, func(item Repository) bool { return item.Root == "" }) {
		return nil
	}
	return ErrExcludeMissing
}

// selector evaluates the rules while the folder is read from the top down.
type selector struct {
	exclude      gitignore.Patterns
	excludeRoot  string
	repositories map[string]repository
}

type repository struct {
	patterns gitignore.Patterns
	foldCase bool
}

func (r Rules) selector() *selector {
	s := &selector{
		exclude:      gitignore.Parse([]byte(strings.Join(r.Exclude, "\n")), false),
		excludeRoot:  r.ExcludeRoot,
		repositories: map[string]repository{},
	}
	for _, item := range r.Repositories {
		s.repositories[item.Root] = repository{patterns: gitignore.Parse(item.Patterns, item.IgnoreCase), foldCase: item.IgnoreCase}
	}
	return s
}

// scope holds the patterns that apply inside one directory. Outside every
// repository it is nil.
type scope struct {
	// outer is the scope of the parent directory in the same repository.
	outer    *scope
	root     string
	patterns gitignore.Patterns
	repository
}

// enter returns the scope for the content of a directory. hasGit and hasIgnore
// report a .git entry and a regular .gitignore file in it.
func (s *selector) enter(folder, directory string, outer *scope, hasGit, hasIgnore bool) (*scope, error) {
	known, listed := s.repositories[directory]
	if hasGit || listed {
		outer = &scope{root: directory, repository: known}
	} else if outer == nil {
		return nil, nil
	}
	if !hasIgnore {
		return outer, nil
	}
	data, err := os.ReadFile(filepath.Join(folder, filepath.FromSlash(directory), ".gitignore"))
	if err != nil {
		return nil, err
	}
	patterns := gitignore.Parse(data, outer.foldCase)
	if patterns.Empty() {
		return outer, nil
	}
	inner := &scope{outer: outer, root: directory, patterns: patterns, repository: outer.repository}
	return inner, nil
}

// excluded applies remote.exclude. A parent was checked before.
func (s *selector) excluded(path string, directory bool) bool {
	if s.exclude.Empty() || path == s.excludeRoot || !within(path, s.excludeRoot) {
		return false
	}
	return s.exclude.Match(below(path, s.excludeRoot), directory) == gitignore.Ignored
}

// ignored applies the patterns of the repository, the most specific first.
func (c *scope) ignored(path string, directory bool) bool {
	if c == nil {
		return false
	}
	at := c
	for ; ; at = at.outer {
		if result := at.patterns.Match(below(path, at.root), directory); result != gitignore.None {
			return result == gitignore.Ignored
		}
		if at.outer == nil {
			break
		}
	}
	// The outermost scope belongs to the repository's top directory.
	return at.repository.patterns.Match(below(path, at.root), directory) == gitignore.Ignored
}

func below(path, root string) string {
	if root == "" {
		return path
	}
	return path[len(root)+1:]
}
