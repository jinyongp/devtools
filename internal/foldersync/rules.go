package foldersync

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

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
	// Open answers for a .git entry that is not listed, with the files that Git
	// manages there. Each side has its own. Calls can run in parallel.
	Open func(root string) (Repository, []string, error)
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

// Excluder tells for the files of the folder whether remote.exclude leaves them
// out.
func (r Rules) Excluder() func(path string) bool {
	s := r.selector()
	if s.exclude.Empty() {
		return func(string) bool { return false }
	}
	return s.excludedAbove
}

// selector evaluates the rules while the folder is read from the top down.
type selector struct {
	exclude     gitignore.Patterns
	excludeRoot string
	open        func(root string) (Repository, []string, error)

	mu           sync.Mutex
	repositories map[string]repository
	// opened and managed come from open.
	opened  []Repository
	managed []string
}

type repository struct {
	patterns gitignore.Patterns
	foldCase bool
}

func (r Rules) selector() *selector {
	s := &selector{
		exclude:      gitignore.Parse([]byte(strings.Join(r.Exclude, "\n")), false),
		excludeRoot:  r.ExcludeRoot,
		open:         r.Open,
		repositories: map[string]repository{},
	}
	for _, item := range r.Repositories {
		s.repositories[item.Root] = item.parse()
	}
	return s
}

func (r Repository) parse() repository {
	return repository{patterns: gitignore.Parse(r.Patterns, r.IgnoreCase), foldCase: r.IgnoreCase}
}

// repository returns what is known about a repository. It asks for one that is
// not listed when it has a .git entry.
func (s *selector) repository(root string, hasGit bool) (repository, bool, error) {
	s.mu.Lock()
	known, listed := s.repositories[root]
	s.mu.Unlock()
	if listed || !hasGit || s.open == nil {
		return known, listed, nil
	}
	opened, managed, err := s.open(root)
	if err != nil {
		return known, false, err
	}
	known = opened.parse()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repositories[root] = known
	s.opened = append(s.opened, opened)
	for _, path := range managed {
		s.managed = append(s.managed, joined(root, path))
	}
	return known, true, nil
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
	known, listed, err := s.repository(directory, hasGit)
	if err != nil {
		return nil, err
	}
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
		return nil, &PathError{Path: joined(directory, ".gitignore"), Err: err}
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

// excludedAbove applies remote.exclude to a path and its parents.
func (s *selector) excludedAbove(path string) bool {
	for i := range path {
		if path[i] == '/' && s.excluded(path[:i], true) {
			return true
		}
	}
	return s.excluded(path, false)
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
