package gitsync

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/testfs"
)

// sides is a project here with its remote copy.
type sides struct {
	*project
	there   *project
	private string
	copy    string
	exclude []string
	// index is set as in a hook.
	index string
	idle  bool
	// during runs when both sides are about to put the Git state in place.
	during func()
}

func newSides(p *project) *sides {
	p.t.Helper()
	directory := testfs.TempDir(p.t)
	s := &sides{project: p, private: filepath.Join(directory, "here"), copy: filepath.Join(directory, "there"), exclude: []string{}}
	s.there = &project{t: p.t, folder: filepath.Join(s.copy, "files")}
	return s
}

type end struct {
	io.Reader
	io.WriteCloser
}

func connect() (here, there end) {
	up, upWrite := io.Pipe()
	down, downWrite := io.Pipe()
	return end{down, upWrite}, end{up, downWrite}
}

// once passes the files of one side from their exchange to the one of Git.
type once struct {
	ready chan struct{}
	files foldersync.Files
	err   error
	done  sync.Once
}

func newOnce() *once { return &once{ready: make(chan struct{})} }

func (o *once) set(files foldersync.Files) {
	o.done.Do(func() { o.files = files; close(o.ready) })
}
func (o *once) fail(err error) { o.done.Do(func() { o.err = err; close(o.ready) }) }
func (o *once) wait(ctx context.Context) (foldersync.Files, error) {
	select {
	case <-o.ready:
		return o.files, o.err
	case <-ctx.Done():
		return foldersync.Files{}, ctx.Err()
	}
}

// exchange runs the exchanges of the files and of Git together, as a remote run
// does.
func (s *sides) exchange() (Result, foldersync.Result, error) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// Nothing takes that long, so this tells what it waits for.
	stuck := time.AfterFunc(55*time.Second, func() {
		stacks := make([]byte, 1<<20)
		s.t.Logf("%s", stacks[:runtime.Stack(stacks, true)])
	})
	defer stuck.Stop()
	here, there := newOnce(), newOnce()
	rules := foldersync.Rules{Exclude: s.exclude}
	git := Local{
		Folder: s.folder, Private: s.private, Lock: filepath.Join(s.private, "lock"), Remote: "build", Index: s.index,
		Excluded: rules.Excluder(), Settled: here.wait, Waiting: func(lock string) { s.t.Logf("waits for %q", lock) },
	}.Begin(ctx)
	rules.Open = git.Open
	files := foldersync.Local{Folder: s.folder, Private: s.private, Kept: filepath.Join(s.private, "kept"), Settled: func(f foldersync.Files) {
		if s.during != nil {
			s.during()
		}
		here.set(f)
	}}
	prepared, err := files.Prepare(ctx, foldersync.Request{Rules: rules})
	if err != nil {
		return Result{}, foldersync.Result{}, err
	}
	defer prepared.Close()
	remote := Remote{Directory: s.copy, Folder: s.there.folder, Idle: func() bool { return s.idle }, Settled: there.wait}.Begin(ctx)
	remoteFiles := foldersync.Remote{Directory: s.copy, Tracked: remote.Tracked, Open: remote.Open, Settled: there.set}
	filesHere, filesThere := connect()
	gitHere, gitThere := connect()
	var wait sync.WaitGroup
	var filesErr, gitErr, filesServed, gitServed error
	var result Result
	var moved foldersync.Result
	wait.Go(func() {
		moved, filesErr = prepared.Run(ctx, filesHere)
		here.fail(fmt.Errorf("the files: %v", filesErr))
		_ = filesHere.Close()
	})
	wait.Go(func() {
		filesServed = remoteFiles.Serve(ctx, filesThere)
		there.fail(fmt.Errorf("the files there: %v", filesServed))
		_ = filesThere.Close()
	})
	wait.Go(func() {
		result, gitErr = git.Run(gitHere)
		_ = gitHere.Close()
	})
	wait.Go(func() {
		gitServed = remote.Serve(gitThere)
		_ = gitThere.Close()
	})
	wait.Wait()
	for _, err := range []error{filesErr, filesServed, gitErr, gitServed} {
		if err != nil {
			return result, moved, err
		}
	}
	return result, moved, nil
}

func (s *sides) sync() Result {
	s.t.Helper()
	result, _, err := s.exchange()
	if err != nil {
		s.t.Fatal(err)
	}
	return result
}

var installed = sync.OnceValues(func() (*git, error) { return findGit(context.Background(), nil) })

// describe shows everything that Git tells about a repository.
func (p *project) describe() string {
	p.t.Helper()
	text := &strings.Builder{}
	show := func(name string, arguments ...string) {
		// Starting a program takes long on Windows. The others tell the same in
		// other words, or about what does not depend on the system.
		if runtime.GOOS == "windows" && !slices.Contains([]string{"unrefreshed", "head", "refs", "status", "index", "stash", "submodules"}, name) {
			return
		}
		output, err := p.command(arguments...).CombinedOutput()
		fmt.Fprintf(text, "== %s\n%s", name, strings.ReplaceAll(string(output), p.folder, "FOLDER"))
		if err != nil {
			fmt.Fprintf(text, "(%v)\n", err)
		}
	}
	// This one does not look at the files again, so it must come first.
	show("unrefreshed", "diff-files", "--name-status")
	show("head", "symbolic-ref", "-q", "HEAD")
	show("refs", "for-each-ref", "--format=%(refname) %(objectname) %(symref) %(upstream)", "refs/heads", "refs/tags", "refs/remotes", "refs/notes")
	show("log", "log", "--exclude=refs/devtools/*", "--all", "--graph", "--format=%h %an %s %d")
	show("status", "status", "--porcelain=v2", "--branch", "--show-stash")
	show("long status", "status")
	show("staged", "diff", "--cached", "--binary")
	show("unstaged", "diff", "--binary")
	show("index", "ls-files", "--stage", "-t", "-v")
	show("stash", "stash", "list", "--format=%H %gd %gs %gn %ge %gD", "--date=raw")
	show("describe", "describe", "--always", "--tags", "--dirty", "--long")
	show("short", "rev-parse", "--short", "HEAD")
	show("remotes", "remote", "--verbose")
	show("submodules", "submodule", "status")
	directory := strings.TrimSpace(p.git("rev-parse", "--absolute-git-dir"))
	g, err := installed()
	if err != nil {
		p.t.Fatal(err)
	}
	r, err := open(p.t.Context(), g, p.folder, directory)
	if err != nil {
		p.t.Fatal(err)
	}
	unfinished, _, err := r.read(p.t.Context())
	if err != nil {
		p.t.Fatal(err)
	}
	for _, name := range slices.Sorted(maps.Keys(unfinished.Operation)) {
		fmt.Fprintf(text, "== %s\n%s\n", name, unfinished.Operation[name])
	}
	// How full a sparse checkout is depends on how the index is stored, and so
	// does the advice about it.
	plain := regexp.MustCompile(` with \d+% of tracked files present|(?m)^hint: .*\n|(, )?refs/devtools/[^,)\n]*`).ReplaceAllString(text.String(), "")
	// Older versions of Git show every reference in the history.
	return strings.ReplaceAll(strings.ReplaceAll(plain, "(, ", "("), "  ()\n", " \n")
}

// sound checks the objects and references.
func (p *project) sound() {
	p.t.Helper()
	output, err := p.command("fsck", "--full", "--strict", "--no-dangling", "--no-progress").CombinedOutput()
	for line := range strings.Lines(string(output)) {
		// Git itself leaves the empty tree out after "switch --orphan".
		if !strings.HasPrefix(line, "notice: ") && !strings.HasPrefix(line, "hint: ") && !strings.HasPrefix(line, "missing tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904") {
			p.t.Fatalf("fsck: %v\n%s", err, output)
		}
	}
}

// equal compares both sides, and checks that an exchange changed nothing here.
func (s *sides) equal(name string) {
	s.t.Helper()
	compare(s.t, name, s.describe(), s.there.describe())
	s.sound()
	s.there.sound()
}

func compare(t *testing.T, name, here, there string) {
	t.Helper()
	if here == there {
		return
	}
	a, b := strings.Split(here, "\n"), strings.Split(there, "\n")
	at := 0
	for at < len(a) && at < len(b) && a[at] == b[at] {
		at++
	}
	part := func(lines []string) string { return strings.Join(lines[max(0, at-6):min(len(lines), at+12)], "\n") }
	t.Fatalf("%s\n--- here\n%s\n--- there\n%s", name, part(a), part(b))
}

// snapshot reads all Git files of a folder, to find what an exchange changed.
func snapshot(t *testing.T, folder string) map[string]string {
	t.Helper()
	found := map[string]string{}
	err := filepath.WalkDir(folder, func(path string, item os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := item.Info()
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(folder, path)
		if !strings.Contains("/"+filepath.ToSlash(relative)+"/", "/.git/") {
			return nil
		}
		if item.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			at := info.ModTime().UnixNano()
			if strings.Contains(filepath.ToSlash(relative), ".git/objects/") || strings.HasPrefix(item.Name(), "sharedindex.") {
				// Git renews the time of objects when it reads some forms of an index.
				at = 0
			}
			found[relative] = fmt.Sprintf("%v %v %s", info.Mode(), at, data)
		} else if item.IsDir() {
			at := info.ModTime().UnixNano()
			if strings.HasSuffix(filepath.ToSlash(relative), ".git/lfs/tmp") || runtime.GOOS == "windows" {
				// Every start of Git LFS uses it. Windows notes the time of a
				// directory some time after the change.
				at = 0
			}
			found[relative] = fmt.Sprintf("%v %v", info.Mode(), at)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func untouched(t *testing.T, name, folder string, before map[string]string) {
	t.Helper()
	after := snapshot(t, folder)
	names := maps.Clone(before)
	maps.Copy(names, after)
	for path := range names {
		if before[path] != after[path] {
			t.Errorf("%s: the exchange changed %s\nbefore: %.200q\nafter:  %.200q", name, path, before[path], after[path])
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

func TestExchangeSendsTheStateAsItIs(t *testing.T) {
	t.Parallel()
	p := newProject(t)
	p.write("a=1 sub/b=1 sub/c=1 d=1 ignored=1 .gitignore=ignored")
	p.git("add", "--all")
	p.git("commit", "--quiet", "--message", "one")
	p.git("tag", "--annotate", "--message", "first", "v1")
	p.git("switch", "--quiet", "--create", "other/topic")
	p.write("a=topic")
	p.git("commit", "--quiet", "--all", "--message", "topic")
	p.git("switch", "--quiet", "main")
	p.git("remote", "add", "origin", "https://user:secret@example.invalid/x.git")
	p.git("update-ref", "refs/remotes/origin/main", "main")
	p.git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	p.git("branch", "--quiet", "--set-upstream-to", "origin/main")
	p.write("d=stash1")
	p.git("stash", "push", "--quiet", "--message", "first")
	p.write("d=stash2")
	p.git("stash", "push", "--quiet", "--message", "second one")
	p.write("a=2 sub/b=staged")
	p.git("commit", "--quiet", "--message", "two", "a")
	p.git("add", "sub/b")
	p.write("sub/b=unstaged new=1 later=1 -sub/c")
	p.git("add", "--intent-to-add", "later")
	s := newSides(p)
	before := snapshot(t, p.folder)
	for _, name := range []string{"first", "again"} {
		result := s.sync()
		if len(result.Saved)+len(result.Updated)+len(result.LeftThere)+len(result.LeftHere) != 0 || result.MissingThere != "" {
			t.Fatalf("%s: %+v", name, result)
		}
		untouched(t, name, p.folder, before)
	}
	if url := s.there.git("config", "remote.origin.url"); url != "https://example.invalid/x.git\n" {
		t.Fatalf("remote address: %s", url)
	}
	here := strings.ReplaceAll(s.describe(), "user:secret@", "")
	compare(t, "state", here, s.there.describe())
}
