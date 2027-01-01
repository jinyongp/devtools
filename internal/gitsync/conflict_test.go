package gitsync

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func (p *project) id(name string) string {
	p.t.Helper()
	return strings.TrimSpace(p.git("rev-parse", "--verify", name))
}

func (p *project) lines(files ...string) *project {
	p.t.Helper()
	for _, line := range files {
		p.do(line)
	}
	return p
}

// sent returns a project whose copy is up to date.
func sent(t *testing.T) *sides {
	t.Helper()
	s := newSides(plainProject(t))
	s.sync()
	return s
}

func names(list []Saved) string {
	result := []string{}
	for _, saved := range list {
		result = append(result, strings.TrimPrefix(saved.Root+" ", " ")+saved.Name+" > "+saved.As)
	}
	return strings.Join(result, ", ")
}

func TestBothSidesChanged(t *testing.T) {
	t.Run("the same branch", func(t *testing.T) {
		t.Parallel()
		s := sent(t)
		s.lines("write y=here", "commit --quiet --all --message here")
		s.there.lines("write x=there", "commit --quiet --all --message there", "tag both", "switch --quiet --create more")
		mine, other := s.id("main"), s.there.id("main")
		result := s.sync()
		if names(result.Saved) != "refs/heads/main > refs/devtools/build/heads/main" || s.id("main") != mine || s.id("refs/devtools/build/heads/main") != other || s.id("both") != other || s.id("more") != other {
			t.Fatalf("%+v\n%s", result, s.describe())
		}
		// The branch there was new, so HEAD could follow.
		if s.git("symbolic-ref", "HEAD") != "refs/heads/more\n" {
			t.Fatal(s.describe())
		}
		s.equal("afterwards")
		// The saved commit stays when there is another one.
		s.do("switch --quiet main")
		s.sync()
		s.lines("write y=again", "commit --quiet --all --message again")
		s.there.lines("write y=different", "commit --quiet --all --message different")
		second := s.there.id("main")
		result = s.sync()
		if names(result.Saved) != "refs/heads/main > refs/devtools/build-2/heads/main" || s.id("refs/devtools/build/heads/main") != other || s.id("refs/devtools/build-2/heads/main") != second {
			t.Fatalf("%+v", result)
		}
		s.equal("after the second conflict")
		if result = s.sync(); len(result.Saved) != 0 {
			t.Fatalf("reported again: %+v", result)
		}
	})
	t.Run("nothing to save", func(t *testing.T) {
		t.Parallel()
		s := sent(t)
		// The same commits on both sides, and one more here.
		s.lines("write y=2", "commit --quiet --all --message same", "tag moved", "branch --delete --force topic", "write y=3", "commit --quiet --all --message more")
		s.there.lines("write y=2", "commit --quiet --all --message same", "tag moved", "branch --delete --force topic")
		if result := s.sync(); len(result.Saved)+len(result.Updated) != 0 {
			t.Fatalf("%+v", result)
		}
		s.equal("afterwards")
	})
	t.Run("tags, deletions and remote branches", func(t *testing.T) {
		t.Parallel()
		p := plainProject(t)
		p.lines("tag moved", "tag deleted", "branch gone", "update-ref refs/remotes/origin/main main")
		s := newSides(p)
		s.sync()
		s.lines("tag --force moved topic", "tag --delete deleted", "branch --force gone topic", "update-ref refs/remotes/origin/main topic")
		s.there.lines("tag --force moved topic~1", "tag --force deleted topic", "branch --delete --force gone", "update-ref refs/remotes/origin/main topic~1", "tag made")
		result := s.sync()
		if names(result.Saved) != "refs/tags/deleted > refs/devtools/build/tags/deleted, refs/tags/moved > refs/devtools/build/tags/moved" {
			t.Fatalf("%+v", result)
		}
		if s.id("moved") != s.id("topic") || s.id("gone") != s.id("topic") || s.try("rev-parse", "--verify", "deleted") == nil || s.id("made") != s.id("main") || s.id("origin/main") != s.id("topic") {
			t.Fatal(s.describe())
		}
		s.equal("afterwards")
	})
	t.Run("staging", func(t *testing.T) {
		t.Parallel()
		s := sent(t)
		s.lines("write y=here", "add y")
		s.there.lines("write x=there", "add x")
		result := s.sync()
		if len(result.IndexKept) != 1 || s.git("diff", "--cached", "--name-only") != "y\n" || s.git("diff", "--name-only") != "x\n" {
			t.Fatalf("%+v\n%s", result, s.describe())
		}
		s.equal("afterwards")
	})
	t.Run("current branch", func(t *testing.T) {
		t.Parallel()
		s := sent(t)
		s.do("switch --quiet topic")
		s.there.lines("switch --quiet --detach", "write y=alone", "commit --quiet --all --message alone")
		alone := s.there.id("HEAD")
		result := s.sync()
		if len(result.HeadKept) != 1 || names(result.Saved) != "HEAD > refs/devtools/build/HEAD" || s.id("refs/devtools/build/HEAD") != alone || s.git("symbolic-ref", "HEAD") != "refs/heads/topic\n" {
			t.Fatalf("%+v\n%s", result, s.describe())
		}
		s.equal("afterwards")
	})
	t.Run("stashes", func(t *testing.T) {
		t.Parallel()
		p := plainProject(t)
		p.lines("write x=1", "stash push --quiet --message one", "write x=2", "stash push --quiet --message two")
		s := newSides(p)
		s.sync()
		s.lines("write x=here", "stash push --quiet --message here")
		s.there.lines("stash drop --quiet stash@{1}", "write x=there", "stash push --quiet --message there")
		s.sync()
		if got := s.git("stash", "list", "--format=%gs"); got != "On main: there\nOn main: here\nOn main: two\n" {
			t.Fatal(got)
		}
		s.equal("afterwards")
	})
	t.Run("a merge that was finished there and aborted here", func(t *testing.T) {
		t.Parallel()
		p := plainProject(t)
		p.do("! merge topic")
		s := newSides(p)
		s.sync()
		s.do("merge --abort")
		s.lines("write y=here", "commit --quiet --all --message here")
		s.there.lines("write x=done", "add x", "commit --quiet --no-edit")
		merged := s.there.id("main")
		if result := s.sync(); names(result.Saved) != "refs/heads/main > refs/devtools/build/heads/main" || s.id("refs/devtools/build/heads/main") != merged {
			t.Fatalf("%+v", result)
		}
		if _, err := os.Lstat(filepath.Join(s.folder, ".git", "MERGE_HEAD")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		s.equal("afterwards")
	})
	t.Run("names that exclude each other", func(t *testing.T) {
		t.Parallel()
		s := sent(t)
		s.lines("branch --delete --force topic", "branch made")
		s.there.lines("branch --delete --force topic", "branch topic/inner", "branch made/inner")
		result := s.sync()
		if names(result.Saved) != "refs/heads/made/inner > refs/devtools/build/heads/made/inner" || s.id("topic/inner") != s.id("main") {
			t.Fatalf("%+v\n%s", result, s.describe())
		}
		s.equal("afterwards")
	})
}

// TestSpellings covers names that differ only in upper and lower case between
// file systems that can and cannot tell them apart.
func TestSpellings(t *testing.T) {
	apart := func(t *testing.T) *project {
		t.Parallel()
		p := plainProject(t)
		if p.try("config", "core.ignorecase") == nil {
			t.Skip("the file system cannot tell the names apart")
		}
		return p
	}
	t.Run("made there", func(t *testing.T) {
		p := apart(t)
		p.do("config core.ignorecase true")
		s := newSides(p)
		s.sync()
		s.there.lines("switch --quiet --create Topic", "write x=there", "commit --quiet --all --message there")
		here, there := s.id("topic"), s.there.id("Topic")
		if result := s.sync(); names(result.Saved) != "refs/heads/Topic > refs/devtools/build/heads/Topic" || len(result.HeadKept) != 1 {
			t.Fatalf("%+v", result)
		}
		if s.id("topic") != here || s.id("refs/devtools/build/heads/Topic") != there || s.git("for-each-ref", "refs/heads/Topic") != "" {
			t.Fatal(s.describe())
		}
		s.equal("afterwards")
		before := snapshot(t, s.folder)
		s.sync()
		untouched(t, "again", s.folder, before)
	})
	t.Run("made here", func(t *testing.T) {
		s := newSides(apart(t))
		s.sync()
		copies := Remote{Directory: s.copy}.store()
		known := copies.load("")
		known.Initial += "\tignorecase = true\n"
		if err := copies.save(known, nil, known.Format); err != nil {
			t.Fatal(err)
		}
		s.lines("branch Topic main", "branch other main")
		before := snapshot(t, s.folder)
		for range 2 {
			if result := s.sync(); len(result.LeftThere) != 1 || result.LeftThere[0].Name != "refs/heads/Topic" || len(result.Saved) > 0 {
				t.Fatalf("%+v", result)
			}
			untouched(t, "here", s.folder, before)
			if s.there.id("topic") != s.id("topic") || s.there.id("other") != s.id("other") || s.there.git("for-each-ref", "refs/heads/Topic") != "" {
				t.Fatal(s.there.describe())
			}
		}
		s.lines("branch --delete --force topic")
		s.sync()
		s.equal("afterwards")
	})
}

func TestOtherWorktrees(t *testing.T) {
	t.Parallel()
	p := plainProject(t)
	p.lines("worktree add --quiet ../other topic", "branch third", "branch fourth", "worktree add --quiet --detach ../rebasing third")
	other := &project{t: t, folder: filepath.Join(filepath.Dir(p.folder), "other")}
	rebasing := &project{t: t, folder: filepath.Join(filepath.Dir(p.folder), "rebasing")}
	rebasing.lines("switch --quiet third", "write x=third", "commit --quiet --all --message third", "! rebase topic")
	s := newSides(p)
	s.sync()
	before, third := other.git("rev-parse", "HEAD"), s.id("third")
	s.there.lines("switch --quiet topic", "write y=there", "commit --quiet --all --message there", "branch --force third topic", "branch --force fourth topic")
	moved := s.there.id("topic")
	result := s.sync()
	if names(result.Saved) != "refs/heads/third > refs/devtools/build/heads/third, refs/heads/topic > refs/devtools/build/heads/topic" || len(result.HeadKept) != 1 {
		t.Fatalf("%+v", result)
	}
	if s.id("refs/devtools/build/heads/topic") != moved || s.id("fourth") != moved || s.id("third") != third || s.git("symbolic-ref", "HEAD") != "refs/heads/main\n" {
		t.Fatal(s.describe())
	}
	if got := other.git("rev-parse", "HEAD") + other.git("status", "--porcelain"); got != before {
		t.Fatal(got)
	}
	s.sound()
}

func TestLocks(t *testing.T) {
	lockOf := func(s *sides, name string) string { return filepath.Join(s.folder, ".git", name+".lock") }
	files := []string{"index", "HEAD", "refs/heads/main", "refs/stash", "packed-refs"}
	here := files
	if info, err := os.Stat(filepath.Join(sent(t).folder, ".git", "reftable")); err == nil && info.IsDir() {
		here = []string{"index", "reftable/tables.list"}
	}
	for _, name := range here {
		t.Run("waits for a running command/"+name, func(t *testing.T) {
			t.Parallel()
			s := sent(t)
			s.there.lines("write y=stashed", "stash push --quiet", "write x=there", "commit --quiet --all --message there", "branch --delete --force topic", "switch --quiet --create next")
			s.do("pack-refs --all")
			if err := os.WriteFile(lockOf(s, name), nil, 0600); err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			timer := time.AfterFunc(1700*time.Millisecond, func() { _ = os.Remove(lockOf(s, name)) })
			s.sync()
			timer.Stop()
			if time.Since(started) < 1700*time.Millisecond {
				t.Fatal("did not wait")
			}
			s.equal(name)
		})
	}
	t.Run("takes over what a killed exchange left", func(t *testing.T) {
		t.Parallel()
		s := sent(t)
		s.there.lines("write x=there", "commit --quiet --all --message there")
		gone := filepath.Join(filepath.Dir(s.private), "gone")
		for name, owner := range map[string]string{"index": filepath.Join(s.private, "lock"), "refs/stash": gone} {
			if err := os.WriteFile(lockOf(s, name), []byte(lockMark+owner), 0600); err != nil {
				t.Fatal(err)
			}
		}
		s.there.lines("write y=stashed", "stash push --quiet")
		s.sync()
		s.equal("afterwards")
	})
	t.Run("there", func(t *testing.T) {
		t.Parallel()
		s := sent(t)
		s.idle = true
		s.there.do("pack-refs --all")
		for _, name := range files {
			if err := os.WriteFile(filepath.Join(s.there.folder, ".git", name+".lock"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		s.lines("write x=here", "stash push --quiet", "write y=2", "commit --quiet --all --message here", "branch --delete --force topic", "switch --quiet --create next")
		s.sync()
		s.equal("afterwards")
	})
}

// TestLeftBehindAfterTheLastChange covers a process that ended when everything was
// in place. The next exchange has nothing to change.
func TestLeftBehindAfterTheLastChange(t *testing.T) {
	t.Parallel()
	s := sent(t)
	// The lock of another exchange stays.
	other := filepath.Join(s.folder, ".git", "shallow.lock")
	for path, owner := range map[string]string{s.folder: filepath.Join(s.private, "lock"), s.there.folder: filepath.Join(s.copy, "git-lock")} {
		r := &repository{owner: owner, common: filepath.Join(path, ".git")}
		for _, name := range []string{"index.lock", "refs/stash.lock", "shallow.lock", filepath.Base(r.temporary())} {
			if err := os.WriteFile(filepath.Join(r.common, name), []byte(lockMark+owner), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(other, []byte(lockMark+filepath.Join(s.private, "kcol")), 0600); err != nil {
		t.Fatal(err)
	}
	s.sync()
	for _, side := range []*project{s.project, s.there} {
		side.lines("write x=next", "stash push --quiet")
	}
	left := []string{}
	for _, folder := range []string{s.folder, s.there.folder} {
		_ = filepath.WalkDir(filepath.Join(folder, ".git"), func(path string, item fs.DirEntry, err error) error {
			if err == nil && (strings.HasSuffix(path, ".lock") || strings.HasPrefix(item.Name(), ".devtools-")) {
				left = append(left, path)
			}
			return err
		})
	}
	if !slices.Equal(left, []string{other}) {
		t.Fatalf("%q was left behind", left)
	}
}

// TestLockNamesItsOwner looks at the lock while an exchange takes it. One that is
// killed at any moment must not leave a lock that seems to belong to Git.
func TestLockNamesItsOwner(t *testing.T) {
	t.Parallel()
	r := &repository{owner: "owner", common: t.TempDir()}
	path := filepath.Join(r.common, "index")
	done := make(chan error)
	go func() {
		var err error
		for range 2000 {
			var release func()
			if release, err = r.lock(t.Context(), path); err != nil {
				break
			}
			release()
		}
		done <- err
	}()
	for {
		select {
		case err := <-done:
			if left, listErr := os.ReadDir(filepath.Dir(path)); err != nil || listErr != nil || len(left) != 0 {
				t.Fatal(err, left, listErr)
			}
			return
		default:
		}
		if data, err := os.ReadFile(path + ".lock"); err == nil && string(data) != lockMark+"owner" {
			t.Fatalf("the lock holds %q", data)
		}
	}
}

// TestFilesOfGitInUse changes files of both repositories that another program
// has open for a moment. Windows does not allow that meanwhile.
func TestFilesOfGitInUse(t *testing.T) {
	t.Parallel()
	s := sent(t)
	s.there.lines("write x=there", "add x", "stash push --quiet", "write y=there", "add y")
	s.lines("write new=here", "add new")
	// Files that the exchange replaces, and its own notes.
	held := []string{filepath.Join(s.folder, ".git", "index"), filepath.Join(s.there.folder, ".git", "index")}
	for _, directory := range []string{s.private, s.copy} {
		notes, err := filepath.Glob(filepath.Join(directory, "git", "*"))
		if err != nil || len(notes) == 0 {
			t.Fatal(notes, err)
		}
		held = append(held, notes...)
	}
	files := []*os.File{}
	for _, path := range held {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	free := sync.OnceFunc(func() {
		for _, file := range files {
			_ = file.Close()
		}
	})
	t.Cleanup(free)
	s.during = sync.OnceFunc(func() { time.AfterFunc(300*time.Millisecond, free) })
	s.sync()
	s.equal("afterwards")
}

func TestStateThatMovesMeanwhile(t *testing.T) {
	t.Parallel()
	s := sent(t)
	s.lines("write x=here", "commit --quiet --all --message here")
	moves := 0
	s.during = func() {
		if moves++; moves == 1 {
			s.there.lines("branch late", "tag --annotate --message late latest")
		}
	}
	s.sync()
	s.during = nil
	if s.id("late") == "" || s.id("latest") == "" {
		t.Fatal(s.describe())
	}
	s.equal("afterwards")
}

// TestHalfWrittenStash covers a process that ended between the list of stashes
// and the reference to the newest one.
func TestHalfWrittenStash(t *testing.T) {
	for _, command := range []string{"", "stash push --quiet --message more", "stash drop --quiet", "stash clear"} {
		for _, half := range []string{"here", "there"} {
			t.Run(half+"/"+command, func(t *testing.T) {
				t.Parallel()
				p := plainProject(t)
				p.lines("write x=1", "stash push --quiet --message one", "write x=2", "stash push --quiet --message two", "write x=3")
				s := newSides(p)
				s.sync()
				side, other := s.project, s.there
				if half == "there" {
					side, other = other, side
				}
				if err := os.WriteFile(filepath.Join(side.folder, ".git", "refs", "stash"), []byte(side.id("stash@{1}")+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				other.do("write y=2")
				if command != "" {
					other.do(command)
				} else {
					other.do("tag made")
				}
				s.sync()
				s.equal("afterwards")
				want := map[string]int{"": 2, "stash push --quiet --message more": 3, "stash drop --quiet": 1, "stash clear": 0}[command]
				if got := strings.Count(s.git("stash", "list"), "\n"); got != want {
					t.Fatalf("%d stashes", got)
				}
			})
		}
	}
}

// TestFileAsNewAsTheIndex changes a file so shortly after Git saw it that only
// the age of the index tells.
func TestFileAsNewAsTheIndex(t *testing.T) {
	t.Parallel()
	p := plainProject(t)
	p.do("config core.trustctime false")
	second := time.Now().Add(-time.Hour).Truncate(time.Second)
	set := func(name string, after time.Duration) {
		t.Helper()
		if err := os.Chtimes(filepath.Join(p.folder, filepath.FromSlash(name)), second.Add(after), second.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	s := newSides(p)
	s.sync()
	set("y", 100*time.Millisecond)
	p.do("update-index --refresh")
	p.write("y=2")
	set("y", 500*time.Millisecond)
	set(".git/index", 900*time.Millisecond)
	s.there.lines("write x=staged", "add x")
	s.sync()
	if got := p.git("diff-files", "--name-only"); got != "y\n" {
		t.Fatalf("changed here: %q", got)
	}
	if got := s.there.git("diff-files", "--name-only"); got != "y\n" {
		t.Fatalf("changed there: %q", got)
	}
}

func TestLostMemory(t *testing.T) {
	build := func(t *testing.T) *sides {
		s := sent(t)
		s.lines("write y=here", "commit --quiet --all --message here", "branch mine")
		s.there.lines("tag made", "write x=staged", "add x", "branch theirs topic")
		return s
	}
	for _, test := range []struct {
		name string
		lost func(s *sides) string
	}{
		{"here", func(s *sides) string { return filepath.Join(s.private, "git") }},
		{"the copy", func(s *sides) string { return s.copy }},
		{"the repository of the copy", func(s *sides) string { return filepath.Join(s.there.folder, ".git") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := build(t)
			if err := os.RemoveAll(test.lost(s)); err != nil {
				t.Fatal(err)
			}
			if result := s.sync(); len(result.Saved) != 0 {
				t.Fatalf("%+v", result)
			}
			if (s.try("rev-parse", "--verify", "made") == nil) != (test.name == "here") {
				t.Fatal(s.describe())
			}
			s.equal("afterwards")
		})
	}
}

func TestRepositoriesComeAndGo(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	if err := os.RemoveAll(filepath.Join(p.folder, ".git")); err != nil {
		t.Fatal(err)
	}
	p.write("x=1")
	s := newSides(p)
	s.sync()
	if _, err := os.Lstat(filepath.Join(s.there.folder, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	// A command there made one meanwhile, which has no place here.
	s.there.do("init --quiet --initial-branch=own")
	p.do("init --quiet --initial-branch=main")
	history(p)
	s.sync()
	s.equal("new")
	if aside, _ := filepath.Glob(filepath.Join(s.copy, "git", "aside-*", "git", "HEAD")); len(aside) != 1 {
		t.Fatalf("the repository made there is lost: %v", aside)
	}
	inner := p.in("sub")
	inner.do("init --quiet --initial-branch=main")
	history(inner)
	s.sync()
	s.equal("with an inner one")
	compare(t, "inner", inner.describe(), s.there.in("sub").describe())
	if err := os.RemoveAll(filepath.Join(inner.folder, ".git")); err != nil {
		t.Fatal(err)
	}
	s.sync()
	s.equal("without the inner one")
	if err := os.RemoveAll(filepath.Join(p.folder, ".git")); err != nil {
		t.Fatal(err)
	}
	s.sync()
	if _, err := os.Lstat(filepath.Join(s.there.folder, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestNoGit(t *testing.T) {
	// Not parallel, because it changes what programs are found.
	s := newSides(plainProject(t))
	empty := t.TempDir()
	path := os.Getenv("PATH")
	t.Setenv("PATH", empty)
	result, _, err := s.exchange()
	if err != nil || result.MissingHere != "Git is not installed" {
		t.Fatalf("%+v %v", result, err)
	}
	if data, err := os.ReadFile(filepath.Join(s.there.folder, "x")); err != nil || string(data) != "main\n" {
		t.Fatalf("%q %v", data, err)
	}
	if runtime.GOOS != "windows" {
		old := filepath.Join(empty, "git")
		if err := os.WriteFile(old, []byte("#!/bin/sh\necho git version 2.17.1\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if result, _, err = s.exchange(); err != nil || result.MissingHere != "Git 2.17.1 is too old, 2.25 or newer is needed" {
			t.Fatalf("%+v %v", result, err)
		}
	}
	t.Setenv("PATH", path)
	s.sync()
	s.equal("with Git")
}

func TestHookSeesItsOwnIndex(t *testing.T) {
	t.Parallel()
	s := sent(t)
	// As "git commit --all" starts a hook: the lock holds what will be committed.
	s.lines("write x=2 y=2")
	lock := filepath.Join(s.folder, ".git", "index.lock")
	data, err := os.ReadFile(filepath.Join(s.folder, ".git", "index"))
	if err == nil {
		err = os.WriteFile(lock, data, 0600)
	}
	if err != nil {
		t.Fatal(err)
	}
	command := s.command("add", "x")
	command.Env = append(command.Env, "GIT_INDEX_FILE="+lock)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, output)
	}
	s.index = ".git/index.lock"
	s.sync()
	if got := s.there.git("diff", "--cached", "--name-only"); got != "x\n" {
		t.Fatalf("staged there: %q", got)
	}
	s.there.lines("write x=formatted", "add x")
	s.sync()
	command = s.command("show", ":x")
	command.Env = append(command.Env, "GIT_INDEX_FILE="+lock)
	if output, err := command.Output(); err != nil || string(output) != "formatted\n" {
		t.Fatalf("%q %v", output, err)
	}
	if got := s.git("show", ":x"); got != "main\n" {
		t.Fatalf("the other index changed: %q", got)
	}
}

func TestExcludedFilesAreNotDeleted(t *testing.T) {
	t.Parallel()
	p := plainProject(t)
	p.lines("write secret/key=1 secret/other=1", "add --all", "commit --quiet --message secret", "update-index --skip-worktree secret/other")
	s := newSides(p)
	s.exclude = []string{"secret", "sub/z"}
	s.sync()
	if _, err := os.Lstat(filepath.Join(s.there.folder, "secret")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if got := s.there.git("status", "--porcelain"); got != "" {
		t.Fatal(got)
	}
	s.there.lines("write x=there", "commit --quiet --all --message there")
	s.sync()
	if got := s.git("status", "--porcelain") + s.git("ls-files", "-v"); got != "H secret/key\nS secret/other\nH sub/z\nH x\nH y\n" {
		t.Fatal(got)
	}
	s.exclude = []string{"sub/z"}
	s.sync()
	if got := s.there.git("status", "--porcelain") + s.there.git("ls-files", "-v"); got != "H secret/key\nS secret/other\nS sub/z\nH x\nH y\n" {
		t.Fatal(got)
	}
	s.exclude = []string{}
	s.sync()
	s.equal("without exclude")
}

func TestHooksOfTheUserDoNotRun(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the hooks are shell scripts")
	}
	p := plainProject(t)
	hooks, ran := filepath.Join(filepath.Dir(p.folder), "hooks"), filepath.Join(filepath.Dir(p.folder), "ran")
	if err := os.Mkdir(hooks, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"reference-transaction", "post-index-change", "pre-auto-gc", "post-checkout", "post-commit", "post-rewrite"} {
		if err := os.WriteFile(filepath.Join(hooks, name), []byte("#!/bin/sh\necho "+name+" >> '"+ran+"'\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	p.do("config core.hooksPath " + hooks)
	for _, event := range []string{"reference-transaction", "post-index-change", "pre-auto-gc"} {
		p.git("config", "--add", "hook.noted.event", event)
	}
	p.git("config", "hook.noted.command", "echo setting >> '"+ran+"'")
	// Signing needs a key that only exists here.
	p.lines("config commit.gpgSign true", "config tag.gpgSign true", "config gpg.program /nonexistent")
	s := newSides(p)
	s.sync()
	// The copy has the hooks of its user.
	s.there.do("config core.hooksPath " + hooks)
	s.there.lines("branch made", "write x=3 y=3", "commit --quiet --all --message three")
	if data, err := os.ReadFile(ran); err != nil || !strings.Contains(string(data), "post-commit") {
		t.Fatalf("the hooks of the test do not work: %s %v", data, err)
	}
	if err := os.Remove(ran); err != nil {
		t.Fatal(err)
	}
	if result := s.sync(); len(result.Updated) != 2 {
		t.Fatalf("%+v", result)
	}
	if data, err := os.ReadFile(ran); err == nil {
		t.Fatalf("hooks ran:\n%s", data)
	}
}

func TestFiltersThatTheOtherSideLacks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the filter is a Unix program")
	}
	p := newProject(t)
	// The files in the folder differ from the stored ones, as with Git LFS.
	p.git("config", "filter.secret.clean", "tr a-z b-za")
	p.git("config", "filter.secret.smudge", "tr b-za a-z")
	p.git("config", "filter.secret.required", "true")
	p.write(".gitattributes=* big=abc small=abc")
	if err := os.WriteFile(filepath.Join(p.folder, ".gitattributes"), []byte("big filter=secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(p.folder, "big"), old, old); err != nil {
		t.Fatal(err)
	}
	p.lines("add --all", "commit --quiet --message filtered")
	if got := p.git("show", ":big"); got != "bcd\n" {
		t.Fatal(got)
	}
	s := newSides(p)
	s.sync()
	clean := func(name string) {
		t.Helper()
		if got := s.there.git("diff-files", "--name-only") + s.there.git("status", "--porcelain") + s.there.git("describe", "--always", "--dirty"); strings.Contains(got, "big") || strings.Contains(got, "dirty") {
			t.Fatalf("%s: %s", name, got)
		}
		if data, err := os.ReadFile(filepath.Join(s.there.folder, "big")); err != nil || string(data) != "abc\n" {
			t.Fatalf("%s: %q %v", name, data, err)
		}
	}
	clean("sent")
	// The index here does not know the file any more.
	touch := func() {
		t.Helper()
		old = old.Add(time.Minute)
		if err := os.Chtimes(filepath.Join(p.folder, "big"), old, old); err != nil {
			t.Fatal(err)
		}
	}
	touch()
	s.sync()
	clean("touched")
	p.write("big=abd")
	s.sync()
	if got := s.there.git("status", "--porcelain"); got != " M big\n" {
		t.Fatalf("changed: %q", got)
	}
	p.write("big=abc")
	touch()
	s.sync()
	clean("changed back")
}

func TestSettings(t *testing.T) {
	t.Parallel()
	p := plainProject(t)
	home := filepath.Dir(p.folder)
	for name, content := range map[string]string{"ignored": "*.global\n", "attributes": "*.bin binary\n"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p.git("config", "core.excludesFile", filepath.Join(home, "ignored"))
	p.git("config", "core.attributesFile", filepath.Join(home, "attributes"))
	p.git("config", "core.autocrlf", "input")
	p.git("config", "branch.main.description", "two\nlines \"quoted\" \\ and # more")
	p.git("config", "remote.a.b.url", "ssh://git:secret@example.invalid/x")
	p.git("config", "credential.helper", "store")
	p.git("config", "http.extraHeader", "Authorization: secret")
	p.git("config", "filter.x.clean", "secret")
	p.git("config", "alias.x", "!secret")
	if err := os.WriteFile(filepath.Join(p.folder, ".git", "info", "exclude"), []byte("local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p.write("a.global=1 local=1 b.bin=1 c=1")
	s := newSides(p)
	s.sync()
	for _, name := range []string{"core.autocrlf", "branch.main.description", "user.name"} {
		if here, there := p.git("config", name), s.there.git("config", name); here != there {
			t.Errorf("%s: %q and %q", name, here, there)
		}
	}
	if got := s.there.git("config", "remote.a.b.url"); got != "ssh://git@example.invalid/x\n" {
		t.Errorf("address: %q", got)
	}
	data, err := os.ReadFile(filepath.Join(s.there.folder, ".git", "config"))
	if err != nil || strings.Contains(string(data), "secret") {
		t.Errorf("%v\n%s", err, data)
	}
	for _, name := range []string{"a.global", "local"} {
		if _, err := os.Lstat(filepath.Join(s.there.folder, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was sent: %v", name, err)
		}
	}
	s.there.write("made.global=1 made=1")
	s.sync()
	if got := s.there.git("status", "--porcelain"); got != "?? b.bin\n?? c\n?? made\n" {
		t.Errorf("status: %q", got)
	}
	if got := s.there.git("check-attr", "binary", "b.bin"); got != "b.bin: binary: set\n" {
		t.Errorf("attributes: %q", got)
	}
	// What a command there sets is not kept and does not come back.
	s.there.do("config core.autocrlf true")
	p.do("config core.eol lf")
	s.sync()
	if got := s.there.git("config", "core.autocrlf") + s.there.git("config", "core.eol") + p.git("config", "core.autocrlf"); got != "input\nlf\ninput\n" {
		t.Errorf("settings: %q", got)
	}
}

func TestAddressWithoutLogin(t *testing.T) {
	for from, want := range map[string]string{
		"https://user:secret@example.invalid/a@b": "https://example.invalid/a@b",
		"https://token@example.invalid/x":         "https://example.invalid/x",
		"https://example.invalid/a@b":             "https://example.invalid/a@b",
		"ssh://git:secret@example.invalid:22/x":   "ssh://git@example.invalid:22/x",
		"ssh://git@example.invalid/x":             "ssh://git@example.invalid/x",
		"git+ssh://git@example.invalid/x":         "git+ssh://git@example.invalid/x",
		"ftp://a:b:c@d@example.invalid/x":         "ftp://example.invalid/x",
		"git@example.invalid:a/b.git":             "git@example.invalid:a/b.git",
		"../library":                              "../library",
		"/a/b@c":                                  "/a/b@c",
		"file:///a@b":                             "file:///a@b",
	} {
		if got := withoutLogin(from); got != want {
			t.Errorf("%s: got %s, want %s", from, got, want)
		}
	}
}

func TestRepositoriesWithoutAllObjects(t *testing.T) {
	t.Parallel()
	p := plainProject(t)
	home := filepath.Dir(p.folder)
	p.lines("config uploadpack.allowFilter true", "config uploadpack.allowAnySHA1InWant true")
	address := "file://" + filepath.ToSlash(p.folder)
	t.Run("partial", func(t *testing.T) {
		t.Parallel()
		clone := &project{t: t, folder: filepath.Join(home, "partial")}
		p.do("clone --quiet --filter=blob:none " + address + " " + clone.folder)
		missing := clone.git("rev-list", "--objects", "--all", "--missing=print")
		if !strings.Contains(missing, "?") {
			t.Fatal("the clone is complete")
		}
		s := newSides(clone)
		s.sync()
		if now := clone.git("rev-list", "--objects", "--all", "--missing=print"); now != missing {
			t.Fatal("objects were downloaded")
		}
		if there := s.there.git("rev-list", "--objects", "--all", "--missing=print"); there != missing {
			t.Fatalf("there: %s\nhere: %s", there, missing)
		}
		s.there.lines("write x=there", "commit --quiet --all --message there")
		s.sync()
		if clone.id("HEAD") != s.there.id("HEAD") || clone.git("show", "HEAD:x") != "there\n" {
			t.Fatal(clone.describe())
		}
		s.sound()
		s.there.sound()
	})
	t.Run("deeper", func(t *testing.T) {
		t.Parallel()
		clone := &project{t: t, folder: filepath.Join(home, "shallow")}
		p.do("clone --quiet --depth 1 " + address + " " + clone.folder)
		s := newSides(clone)
		s.sync()
		s.equal("shallow")
		clone.do("fetch --quiet --unshallow")
		s.sync()
		s.equal("complete")
		if s.there.git("rev-parse", "--is-shallow-repository") != "false\n" {
			t.Fatal("still shallow there")
		}
		clone.do("fetch --quiet --depth 1")
		s.sync()
		s.equal("shallow again")
	})
}

// TestReferencesInTables has a repository here that stores its references in the
// newer form, which the copy does not need.
func TestReferencesInTables(t *testing.T) {
	needs(t, 2, 45)
	follow(t, func() *project {
		p := newProject(t, "--ref-format=reftable")
		history(p)
		return p.lines("write y=stash0", "stash push --quiet --message zero", "write y=stash1", "stash push --quiet --message one")
	},
		commands("commit", "write x=2", "commit --quiet --all --message there", "tag made", "branch --delete --force topic", "branch topic/inner"),
		commands("stash", "stash drop --quiet stash@{1}", "write x=3", "stash push --quiet --message three"),
		commands("clear", "stash clear"),
		commands("detach", "switch --quiet --detach v1"),
		commands("conflict", "write x=4", "commit --quiet --all --message four", "! merge main"),
		commands("solve", "write x=solved", "add x", "commit --quiet --no-edit"),
		commands("unborn", "switch --quiet --orphan empty"),
	)
}

// TestObjectsThatGitRemoved covers objects that a side had and nothing refers to
// any more.
func TestObjectsThatGitRemoved(t *testing.T) {
	t.Run("the tree of an unfinished merge", func(t *testing.T) {
		t.Parallel()
		s := newSides(plainProject(t))
		s.do("! cherry-pick topic~2")
		s.sync()
		s.there.lines("write x=solved", "add x", "gc --quiet --prune=now")
		s.lines("add --all", "commit --quiet --no-edit")
		s.sync()
		s.sound()
		s.there.sound()
	})
	// Only the log of the stashes leads to the second one.
	behind := func(t *testing.T) *sides {
		t.Parallel()
		p := plainProject(t)
		p.lines("write y=first", "stash push --quiet", "write y=second", "stash push --quiet")
		s := newSides(p)
		s.sync()
		return s
	}
	remove := func(p *project, name string) {
		t.Helper()
		id := p.id(name)
		if err := os.Remove(filepath.Join(p.folder, ".git", "objects", id[:2], id[2:])); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("behind a commit there", func(t *testing.T) {
		s := behind(t)
		remove(s.there, "stash@{1}^{tree}")
		s.do("branch kept stash@{1}")
		s.sync()
		s.equal("afterwards")
	})
	t.Run("behind a commit here", func(t *testing.T) {
		s := behind(t)
		remove(s.project, "stash@{1}^{tree}")
		s.there.do("branch kept stash@{1}")
		s.sync()
		s.equal("afterwards")
	})
	t.Run("on both sides", func(t *testing.T) {
		s := behind(t)
		remove(s.project, "stash@{1}^{tree}")
		remove(s.there, "stash@{1}^{tree}")
		s.there.do("branch kept stash@{1}")
		if _, _, err := s.exchange(); err == nil {
			t.Fatal("a damaged repository was accepted")
		} else {
			t.Log(err)
		}
	})
	t.Run("another repository here", func(t *testing.T) {
		t.Parallel()
		s := sent(t)
		s.there.lines("write y=there", "commit --quiet --all --message there")
		if err := os.RemoveAll(filepath.Join(s.folder, ".git")); err != nil {
			t.Fatal(err)
		}
		s.lines("init --quiet --initial-branch=main", "add --all", "commit --quiet --message new")
		s.sync()
		s.equal("afterwards")
	})
}

// TestResolvedConflict covers what "git checkout --merge" needs to bring a
// conflict back. The changed file that led to it is in no commit.
func TestResolvedConflict(t *testing.T) {
	for _, name := range []string{"here", "there"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := sent(t)
			by, other := s.project, s.there
			if name == "there" {
				by, other = s.there, s.project
			}
			by.lines("write x=changed", "switch --quiet --merge topic", "write x=solved", "add x")
			s.sync()
			s.equal("solved")
			if kept := by.git("ls-files", "--resolve-undo"); kept == "" || kept != other.git("ls-files", "--resolve-undo") {
				t.Fatal(kept)
			}
			by.do("checkout --merge x")
			other.do("checkout --merge x")
			compare(t, "again in conflict", by.describe(), other.describe())
		})
	}
}

func TestShallowFetchThere(t *testing.T) {
	t.Parallel()
	origin := plainProject(t)
	build := func() *project {
		p := newProject(t)
		clone := p.in("clone")
		p.git("clone", "--quiet", "file://"+origin.folder, "clone")
		return clone
	}
	p, reference := build(), build()
	s := newSides(p)
	s.sync()
	origin.lines("write y=2", "commit --quiet --all --message two", "write y=3", "commit --quiet --all --message three")
	for _, side := range []*project{s.there, reference} {
		side.do("fetch --quiet --depth=1 origin main")
		side.do("switch --quiet --detach origin/main")
	}
	s.sync()
	s.equal("fetched")
	compare(t, "as if run here", s.describe(), reference.describe())
	before := snapshot(t, p.folder)
	s.sync()
	untouched(t, "again", p.folder, before)
}

func TestObjectFormat(t *testing.T) {
	t.Parallel()
	needs(t, 2, 29)
	p := newProject(t, "--object-format=sha256")
	history(p)
	p.do("write y=changed")
	// Git 2.43 cannot do this.
	_ = p.try("stash", "push", "--quiet")
	s := newSides(p)
	s.sync()
	s.equal("sent")
	s.there.lines("write x=there", "add x", "commit --quiet --message there")
	_ = s.there.try("stash", "pop", "--quiet")
	s.sync()
	s.equal("received")
}
