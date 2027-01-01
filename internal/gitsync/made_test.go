package gitsync

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestRepositoriesMadeThere compares repositories that commands there make with
// making them here.
func TestRepositoriesMadeThere(t *testing.T) {
	for _, test := range []struct {
		name       string
		build      func(p, library *project)
		roots      []string
		operations func(source string) []operation
	}{
		{"submodules", func(p, library *project) {
			p.git("submodule", "--quiet", "add", "--name", "the library", library.folder, "modules/library")
			p.lines("commit --quiet --all --message modules", "submodule --quiet deinit --all --force")
			if err := os.RemoveAll(filepath.Join(p.folder, ".git", "modules")); err != nil {
				t.Fatal(err)
			}
		}, []string{"modules/library", "modules/library/inside"}, func(string) []operation {
			return []operation{
				commands("update", "submodule --quiet update --init --recursive"),
				commands("commit", "in modules/library: switch --quiet --create mine", "in modules/library: write y=there", "in modules/library: commit --quiet --all --message there"),
			}
		}},
		{"clone", nil, []string{"vendor/library"}, func(source string) []operation {
			return []operation{
				{"clone", func(p *project) {
					p.git("clone", "--quiet", source, "vendor/library")
					p.in("vendor/library").lines("write x=changed y=staged", "add y", "branch extra")
				}},
				commands("stash", "in vendor/library: stash push --quiet"),
			}
		}},
		{"shallow clone", nil, []string{"library"}, func(source string) []operation {
			return []operation{{"clone", func(p *project) { p.git("clone", "--quiet", "--depth=1", "file://"+source, "library") }}}
		}},
		{"new", nil, []string{"made", "made/inner"}, func(string) []operation {
			return []operation{
				{"init", func(p *project) {
					p.git("init", "--quiet", "--initial-branch=trunk", "made")
					p.in("made").lines("write .gitignore=ignored x=1 ignored=1", "add --all")
					p.git("init", "--quiet", "--initial-branch=trunk", "made/inner")
				}},
				commands("commit", "in made: commit --quiet --message first", "in made/inner: write x=1", "in made/inner: add x"),
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			library := plainProject(t)
			library.git("submodule", "--quiet", "add", plainProject(t).folder, "inside")
			library.do("commit --quiet --all --message module")
			build := func() *project {
				p := plainProject(t)
				if test.build != nil {
					test.build(p, library)
				}
				return p
			}
			p, reference := build(), build()
			s := newSides(p)
			s.sync()
			for _, operation := range test.operations(library.folder) {
				operation.run(reference)
				operation.run(s.there)
				if result := s.sync(); len(result.Saved)+len(result.LeftHere)+len(result.LeftThere) > 0 {
					t.Fatalf("%s: %+v", operation.name, result)
				}
				s.equal(operation.name)
				for _, root := range append(test.roots, "") {
					if _, err := os.Stat(filepath.Join(s.folder, root, ".git")); errors.Is(err, os.ErrNotExist) {
						t.Fatalf("%s: %s has no repository here", operation.name, root)
					}
					compare(t, operation.name+" in "+root+" (here and as if run here)", s.in(root).describe(), reference.in(root).describe())
					compare(t, operation.name+" in "+root+" (here and there)", s.in(root).describe(), s.there.in(root).describe())
					s.in(root).sound()
				}
			}
		})
	}
}

func TestRepositoriesMadeThereWithoutAPlace(t *testing.T) {
	t.Parallel()
	library := plainProject(t)
	p := plainProject(t)
	p.git("submodule", "--quiet", "add", library.folder, "library")
	p.lines("commit --quiet --all --message modules", "submodule --quiet deinit --all --force")
	s := newSides(p)
	s.sync()
	// The repository of the submodule is still here, which the copy does not know.
	s.there.do("submodule --quiet update --init")
	s.there.do("worktree add --quiet linked topic")
	result := s.sync()
	slices.Sort(result.StayedThere)
	if !slices.Equal(result.StayedThere, []string{"library", "linked"}) {
		t.Fatalf("%+v", result)
	}
	if data, err := os.ReadFile(filepath.Join(s.folder, "linked", "x")); err != nil || string(data) != "topic\n" {
		t.Fatalf("%q %v", data, err)
	}
	s.sound()
	s.sync()
}

func TestRepositoryMadeThereInAPlainFolder(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	if err := os.RemoveAll(filepath.Join(p.folder, ".git")); err != nil {
		t.Fatal(err)
	}
	p.write("x=1 y=1")
	s := newSides(p)
	s.sync()
	s.there.do("init --quiet --initial-branch=main")
	s.sync()
	s.equal("without a commit")
	s.there.lines("add x", "commit --quiet --message first", "add y", "tag made")
	s.sync()
	s.equal("with a commit")
	before := snapshot(t, p.folder)
	s.sync()
	untouched(t, "again", p.folder, before)
	if aside, _ := filepath.Glob(filepath.Join(s.copy, "git", "aside-*")); len(aside) != 0 {
		t.Fatalf("%v was moved away", aside)
	}
}

func TestNamesOfTheOtherSide(t *testing.T) {
	id := strings.Repeat("a", 40)
	good := change{Head: symbolic + "refs/heads/main", Refs: map[string]string{"refs/heads/a": id, "refs/remotes/origin/HEAD": symbolic + "refs/remotes/origin/main", "refs/tags/gone": ""},
		Stash: []stashed{{ID: id, Who: "A <a> 1 +0000", Message: "On main:\tx"}}, Index: &indexChange{Entries: []indexEntry{{Path: "a/b", ID: strings.Repeat("a", 20)}}}}
	if err := good.check("sha1"); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]change{
		"line in a reference": {Refs: map[string]string{"refs/heads/a\ndelete refs/heads/main": id}},
		"space":               {Refs: map[string]string{"refs/heads/a b": id}},
		"outside":             {Refs: map[string]string{"HEAD": id}},
		"value":               {Refs: map[string]string{"refs/heads/a": "main"}},
		"head":                {Head: symbolic + "config"},
		"stash":               {Stash: []stashed{{ID: id, Message: "a\nb"}}},
		"git directory":       {Index: &indexChange{Entries: []indexEntry{{Path: ".Git/hooks/x", ID: strings.Repeat("a", 20)}}}},
		"resolved conflict":   {Index: &indexChange{Undo: []byte("a\x00100644\x000\x000\x00short")}},
		"parent":              {Index: &indexChange{Entries: []indexEntry{{Path: "../x", ID: strings.Repeat("a", 20)}}}},
	} {
		if bad.check("sha1") == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
