package gitsync

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/jinyongp/devtools/internal/testfs"
)

// operation is something that a command does in a project, here or there.
type operation struct {
	name string
	run  func(p *project)
}

func commands(name string, lines ...string) operation {
	return operation{name, func(p *project) {
		p.t.Helper()
		for _, line := range lines {
			p.do(line)
		}
	}}
}

// do runs a line: Git arguments, "! " and arguments that have to fail, or
// "write " and files. "in DIRECTORY: " runs it there.
func (p *project) do(line string) {
	p.t.Helper()
	if place, rest, found := strings.Cut(line, ": "); found && strings.HasPrefix(place, "in ") {
		p.in(place[3:]).do(rest)
		return
	}
	if files, found := strings.CutPrefix(line, "write "); found {
		p.write(files)
		return
	}
	if rest, found := strings.CutPrefix(line, "! "); found {
		if p.try(strings.Fields(rest)...) == nil {
			p.t.Fatalf("git %s: expected a failure", rest)
		}
		return
	}
	p.git(strings.Fields(line)...)
}

// history makes two branches that change the same line of x.
func history(p *project) {
	p.write("x=1 y=1 sub/z=1")
	for _, line := range []string{
		"add --all", "commit --quiet --message one", "tag v1",
		"switch --quiet --create topic", "write x=topic", "commit --quiet --all --message topic1", "write y=topic", "commit --quiet --all --message topic2",
		"write new=topic", "add new", "commit --quiet --message topic3",
		"switch --quiet main", "write x=main", "commit --quiet --all --message main1",
	} {
		p.do(line)
	}
}

var model sync.Once

func plainProject(t *testing.T) *project {
	t.Helper()
	if runtime.GOOS != "windows" {
		p := newProject(t)
		history(p)
		return p
	}
	// Starting Git that often takes long there, so each one is a copy.
	first := &project{t: t, folder: filepath.Join(shared, "model")}
	model.Do(func() {
		if err := os.Mkdir(first.folder, 0700); err != nil {
			t.Fatal(err)
		}
		first.git("init", "--quiet", "--initial-branch=main")
		history(first)
	})
	p := &project{t: t, folder: filepath.Join(testfs.TempDir(t), "project")}
	if err := os.CopyFS(p.folder, os.DirFS(first.folder)); err != nil {
		t.Fatal(err)
	}
	p.git("update-index", "-q", "--refresh")
	return p
}

func TestUnfinishedOperations(t *testing.T) {
	resolve := "write x=resolved"
	for _, test := range []struct {
		name  string
		start []string
		// ends are different ways to go on with a command there.
		ends []operation
	}{
		{"merge", []string{"! merge topic"}, []operation{
			commands("finish", resolve, "add x", "commit --quiet --no-edit"),
			commands("resolve", resolve, "add x"),
			commands("abort", "merge --abort"),
		}},
		{"merge without commit", []string{"merge --no-ff --no-commit topic~2 --strategy ours"}, []operation{
			commands("finish", "commit --quiet --no-edit"),
		}},
		{"squash", []string{"! merge --squash topic"}, []operation{
			commands("finish", resolve, "add x", "commit --quiet --no-edit"),
		}},
		{"rebase", []string{"switch --quiet topic", "write new=dirty", "! rebase --autostash main"}, []operation{
			commands("finish", resolve, "add x", "rebase --continue"),
			commands("abort", "rebase --abort"),
		}},
		{"rebase without a change", []string{"switch --quiet topic", "! rebase main"}, []operation{
			commands("finish", resolve, "add x", "rebase --continue"),
			commands("skip", "rebase --skip"),
			commands("abort", "rebase --abort"),
			commands("quit", "rebase --quit"),
		}},
		{"rebase with patches", []string{"switch --quiet topic", "! -c rebase.backend=apply rebase main"}, []operation{
			commands("finish", resolve, "add x", "rebase --continue"),
			commands("abort", "rebase --abort"),
		}},
		{"rebase with merges", []string{"switch --quiet topic", "! rebase --rebase-merges main"}, []operation{
			commands("finish", resolve, "add x", "rebase --continue"),
		}},
		{"cherry-pick", []string{"! cherry-pick topic~2 topic~1 topic"}, []operation{
			commands("finish", resolve, "add x", "cherry-pick --continue"),
			commands("skip", "cherry-pick --skip"),
			commands("abort", "cherry-pick --abort"),
		}},
		{"revert", []string{"write x=later", "commit --quiet --all --message later", "! revert --no-edit HEAD~1"}, []operation{
			commands("finish", resolve, "add x", "revert --continue"),
			commands("abort", "revert --abort"),
		}},
		{"bisect", []string{"switch --quiet topic", "bisect start --no-checkout topic v1"}, []operation{
			commands("go on", "bisect good"),
			commands("end", "bisect reset"),
		}},
		{"bisect with files", []string{"switch --quiet topic", "bisect start topic v1"}, []operation{
			commands("end", "bisect reset"),
		}},
	} {
		for _, end := range append(test.ends, operation{"nothing", func(*project) {}}) {
			t.Run(test.name+"/"+end.name, func(t *testing.T) {
				t.Parallel()
				build := func() *project {
					p := plainProject(t)
					for _, line := range test.start {
						p.do(line)
					}
					return p
				}
				follow(t, build, end)
			})
		}
	}
}

// follow sends a project, runs each operation there and compares the result
// with running it here.
func follow(t *testing.T, build func() *project, operations ...operation) *sides {
	t.Helper()
	p, reference := build(), build()
	places := strings.NewReplacer(filepath.Dir(p.folder), "HOME", filepath.Dir(reference.folder), "HOME")
	s := newSides(p)
	before := snapshot(t, p.folder)
	s.sync()
	untouched(t, "sent", p.folder, before)
	s.equal("sent")
	for _, operation := range operations {
		operation.run(reference)
		operation.run(s.there)
		result := s.sync()
		if len(result.Saved)+len(result.HeadKept)+len(result.IndexKept)+len(result.LeftHere)+len(result.LeftThere) > 0 {
			t.Fatalf("%s: %+v", operation.name, result)
		}
		here := p.describe()
		compare(t, operation.name+" (here and as if run here)", places.Replace(here), places.Replace(reference.describe()))
		compare(t, operation.name+" (here and there)", here, s.there.describe())
		p.sound()
		s.there.sound()
		before := snapshot(t, p.folder)
		s.sync()
		untouched(t, operation.name, p.folder, before)
	}
	return s
}

func TestCommandsThere(t *testing.T) {
	for _, operation := range []operation{
		commands("commit", "write x=2 added=1", "add --all", "commit --quiet --message there"),
		commands("amend", "commit --quiet --amend --message other"),
		commands("staging", "write x=2 y=2 added=1", "add x added"),
		commands("unstaged", "write x=2 y=2 added=1 -sub"),
		commands("remove", "rm --quiet -r sub"),
		commands("only from the index", "rm --quiet --cached y"),
		commands("rename", "mv y sub/y"),
		commands("intent to add", "write added=1", "add --intent-to-add added"),
		commands("flags", "update-index --skip-worktree x", "update-index --assume-unchanged y"),
		commands("tags", "tag light", "tag --annotate --message text heavy", "tag --delete v1"),
		commands("branches", "branch made", "branch --delete --force topic", "branch topic/inner"),
		commands("branch below a branch", "branch --delete --force topic", "branch topic/inner", "branch --delete topic/inner", "branch topic"),
		commands("switch", "switch --quiet topic"),
		commands("new branch", "switch --quiet --create made", "write x=made", "commit --quiet --all --message made"),
		commands("rename the branch", "branch --move renamed"),
		commands("detach", "switch --quiet --detach topic~1"),
		commands("orphan", "switch --quiet --orphan empty"),
		commands("reset", "reset --quiet --hard HEAD~1"),
		commands("soft reset", "reset --quiet --soft HEAD~1"),
		commands("stash", "write x=stashed", "stash push --quiet --message one", "write y=stashed untracked=1", "stash push --quiet --include-untracked"),
		commands("merge", "write x=topic", "commit --quiet --all --message same", "merge --quiet --no-edit topic"),
		commands("rebase", "switch --quiet topic", "rebase --quiet main --strategy-option theirs"),
		commands("notes", "notes add --message note HEAD"),
		commands("gc", "gc --quiet"),
		commands("packed", "pack-refs --all", "branch --delete --force topic"),
	} {
		t.Run(operation.name, func(t *testing.T) {
			t.Parallel()
			follow(t, func() *project { return plainProject(t) }, operation)
		})
	}
	t.Run("one after another", func(t *testing.T) {
		t.Parallel()
		build := func() *project {
			p := plainProject(t)
			p.do("write y=stash0")
			p.do("stash push --quiet --message zero")
			p.do("write y=stash1")
			p.do("stash push --quiet --message one")
			p.do("write y=stash2")
			p.do("stash push --quiet --message two")
			return p
		}
		follow(t, build,
			commands("drop", "stash drop --quiet stash@{1}"),
			commands("pop", "stash pop --quiet"),
			commands("commit", "commit --quiet --all --message popped"),
			commands("push and drop", "write x=3", "stash push --quiet --message three", "stash drop --quiet stash@{1}"),
			commands("clear", "stash clear"),
			commands("again", "write x=4", "stash push --quiet --message four"),
			commands("conflict", "! merge topic"),
			commands("solve", "write x=solved y=solved", "add x y", "commit --quiet --no-edit"),
		)
	})
}

func TestKindsOfRepositories(t *testing.T) {
	outside := func(p *project, name string) *project {
		return &project{t: p.t, folder: filepath.Join(filepath.Dir(p.folder), name)}
	}
	// source is a repository beside the project.
	source := func(p *project, name string) *project {
		other := outside(p, name)
		if err := os.Mkdir(other.folder, 0700); err != nil {
			p.t.Fatal(err)
		}
		other.do("init --quiet --initial-branch=main")
		history(other)
		return other
	}
	commit := commands("commit", "write x=2", "commit --quiet --all --message there", "tag made")
	for _, test := range []struct {
		name       string
		build      func(p *project) *project
		operations []operation
	}{
		{"empty", func(p *project) *project { return p }, []operation{
			commands("stage", "write x=1", "add x"),
			commands("commit", "commit --quiet --message first"),
		}},
		{"empty with files", func(p *project) *project {
			p.write("x=1 y=1")
			p.do("add x")
			return p
		}, []operation{commands("commit", "commit --quiet --message first")}},
		{"detached", func(p *project) *project {
			history(p)
			p.do("switch --quiet --detach topic~1")
			p.write("y=alone")
			p.do("commit --quiet --all --message alone")
			return p
		}, []operation{commit}},
		{"submodules", func(p *project) *project {
			library := source(p, "library")
			source(p, "deep")
			library.do("submodule --quiet add ../deep inside")
			library.do("commit --quiet --all --message module")
			history(p)
			p.do("submodule --quiet add ../library modules/library")
			p.do("commit --quiet --all --message modules")
			p.do("submodule --quiet update --init --recursive")
			p.do("in modules/library: switch --quiet topic")
			p.do("in modules/library: write y=changed")
			return p
		}, []operation{
			commands("commit in both", "in modules/library: commit --quiet --all --message there", "add modules/library", "commit --quiet --message moved"),
			commands("commit in the deep one", "in modules/library: submodule --quiet update", "in modules/library/inside: switch --quiet --create made", "in modules/library/inside: write x=deep", "in modules/library/inside: commit --quiet --all --message deep"),
			commands("reset", "submodule --quiet update --force --recursive"),
		}},
		{"repository in a repository", func(p *project) *project {
			history(p)
			inner := p.in("inner")
			if err := os.Mkdir(inner.folder, 0700); err != nil {
				p.t.Fatal(err)
			}
			inner.do("init --quiet --initial-branch=main")
			history(inner)
			inner.do("branch --move trunk")
			return p
		}, []operation{
			commands("commit in both", "write x=2", "commit --quiet --all --message there", "in inner: write x=3", "in inner: commit --quiet --all --message there"),
		}},
		{"worktree", func(p *project) *project {
			history(p)
			p.do("worktree add --quiet ../linked topic")
			linked := outside(p, "linked")
			linked.do("write y=linked")
			linked.do("add y")
			return linked
		}, []operation{commands("commit", "commit --quiet --message there")}},
		{"worktree with an unfinished merge", func(p *project) *project {
			history(p)
			p.do("switch --quiet --detach")
			p.do("worktree add --quiet ../linked main")
			linked := outside(p, "linked")
			linked.do("! merge topic")
			return linked
		}, []operation{commands("finish", "write x=resolved", "add x", "commit --quiet --no-edit")}},
		{"shallow", func(p *project) *project {
			full := source(p, "full")
			clone := outside(p, "clone")
			p.do("clone --quiet --depth 1 --no-single-branch file://" + full.folder + " " + clone.folder)
			return clone
		}, []operation{commit}},
		{"shared objects", func(p *project) *project {
			full := source(p, "full")
			clone := outside(p, "clone")
			p.do("clone --quiet --shared " + full.folder + " " + clone.folder)
			return clone
		}, []operation{commit}},
		{"replaced commit", func(p *project) *project {
			history(p)
			p.do("replace --graft main")
			return p
		}, []operation{commit}},
		{"split index", func(p *project) *project {
			history(p)
			p.write("x=2")
			p.do("update-index --split-index")
			p.do("add x")
			return p
		}, []operation{commit}},
		{"sparse", func(p *project) *project {
			history(p)
			p.write("other/a=1 other/b/c=1")
			p.do("add --all")
			p.do("commit --quiet --message more")
			p.do("sparse-checkout set --cone --sparse-index sub")
			return p
		}, []operation{commands("commit", "write sub/z=2", "commit --quiet --all --message there"), commands("switch", "switch --quiet topic")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := follow(t, func() *project { return test.build(newProject(t)) }, test.operations...)
			for _, root := range []string{"modules/library", "modules/library/inside", "inner"} {
				if _, err := os.Lstat(filepath.Join(s.folder, root, ".git")); errors.Is(err, os.ErrNotExist) {
					continue
				}
				compare(t, root, s.in(root).describe(), s.there.in(root).describe())
			}
		})
	}
}
