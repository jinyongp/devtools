package foldersync

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/testfs"
)

// sides is a folder here and its copy, connected without SSH.
type sides struct {
	t      *testing.T
	local  Local
	remote Remote
	// cut closes the connection after this many reads and writes.
	cut int
	// each is called before every read and write of the sending side.
	each func(step int)
}

func newSides(t *testing.T, files string) *sides {
	t.Helper()
	s := sidesIn(t, testfs.TempDir(t))
	if err := os.Mkdir(s.local.Folder, 0700); err != nil {
		t.Fatal(err)
	}
	put(t, s.local.Folder, files)
	return s
}

func sidesIn(t *testing.T, root string) *sides {
	return &sides{
		t:      t,
		local:  Local{Folder: filepath.Join(root, "here"), Private: filepath.Join(root, "private"), Kept: filepath.Join(root, "kept")},
		remote: Remote{Directory: filepath.Join(root, "remote")},
	}
}

// putAt is the time of the last file that put made.
var putAt atomic.Int64

// put creates files from "path=content" and directories from "path/" words, and
// deletes "-path".
func put(t *testing.T, folder, files string) {
	t.Helper()
	for word := range strings.FieldsSeq(files) {
		path, content, file := strings.Cut(word, "=")
		if gone, deleted := strings.CutPrefix(path, "-"); deleted {
			remove(t, filepath.Join(folder, gone))
			continue
		}
		full := filepath.Join(folder, path)
		directory := filepath.Dir(full)
		if !file {
			directory = full
		}
		if err := os.MkdirAll(directory, 0755); err != nil {
			t.Fatal(err)
		}
		if file {
			if err := os.WriteFile(full, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			// An old time keeps the test independent of the clock, which on Windows
			// stands still for up to 16 ms.
			old := time.Now().Add(-time.Hour).UnixNano()
			for last := putAt.Load(); !putAt.CompareAndSwap(last, max(last+int64(time.Millisecond), old)); last = putAt.Load() {
			}
			at := time.Unix(0, putAt.Load())
			if err := os.Chtimes(full, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if info, err := os.Lstat(filepath.Dir(path)); err == nil && info.IsDir() {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
}

// list describes a folder like put does. Links read "path>target".
func list(t *testing.T, folder string) string {
	t.Helper()
	result := []string{}
	err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == folder {
			return err
		}
		name, _ := filepath.Rel(folder, path)
		name = filepath.ToSlash(name)
		switch {
		case entry.IsDir():
			result = append(result, name+"/")
		case entry.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			result = append(result, name+">"+target)
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			result = append(result, name+"="+string(data))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(result, " ")
}

// pipe is one direction of a connection. It holds little, so two sides that
// write at the same time and do not read block each other.
type pipe struct {
	mu     sync.Mutex
	moved  *sync.Cond
	data   []byte
	closed bool
}

const pipeSize = 1 << 10

func newPipe() *pipe {
	p := &pipe{}
	p.moved = sync.NewCond(&p.mu)
	return p
}

func (p *pipe) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.data) == 0 && !p.closed {
		p.moved.Wait()
	}
	if len(p.data) == 0 {
		return 0, io.EOF
	}
	n := copy(b, p.data)
	p.data = p.data[n:]
	p.moved.Broadcast()
	return n, nil
}

func (p *pipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	written := 0
	for written < len(b) {
		for len(p.data) >= pipeSize && !p.closed {
			p.moved.Wait()
		}
		if p.closed {
			return written, io.ErrClosedPipe
		}
		n := min(len(b)-written, pipeSize-len(p.data))
		p.data = append(p.data, b[written:written+n]...)
		written += n
		p.moved.Broadcast()
	}
	return written, nil
}

func (p *pipe) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.moved.Broadcast()
}

// end is one side of a connection.
type end struct{ in, out *pipe }

func (e end) Read(b []byte) (int, error)  { return e.in.Read(b) }
func (e end) Write(b []byte) (int, error) { return e.out.Write(b) }
func (e end) close() {
	e.in.close()
	e.out.close()
}

// wire counts every use of a connection.
type cable struct {
	end
	mu    sync.Mutex
	steps int
	sides *sides
}

func (w *cable) step() error {
	w.mu.Lock()
	w.steps++
	step := w.steps
	w.mu.Unlock()
	if w.sides.each != nil {
		w.sides.each(step)
	}
	if w.sides.cut > 0 && step >= w.sides.cut {
		w.end.close()
		return io.ErrClosedPipe
	}
	return nil
}

func (w *cable) Read(b []byte) (int, error) {
	if err := w.step(); err != nil {
		return 0, err
	}
	return w.end.Read(b[:min(len(b), grain)])
}

func (w *cable) Write(b []byte) (int, error) {
	written := 0
	for len(b) > 0 {
		if err := w.step(); err != nil {
			return written, err
		}
		n, err := w.end.Write(b[:min(len(b), grain)])
		written += n
		if err != nil {
			return written, err
		}
		b = b[n:]
	}
	return written, nil
}

// grain is small enough to interrupt an exchange inside its messages.
const grain = 400

// noise cannot be compressed much.
func noise(seed uint64, size int) string {
	random := rand.New(rand.NewPCG(seed, seed))
	data := make([]byte, size)
	for i := range data {
		data[i] = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_"[random.IntN(64)]
	}
	return string(data)
}

func (s *sides) exchange(request Request) (Result, int, error) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if request.Rules.Exclude == nil {
		request.Rules.Exclude = []string{}
	}
	prepared, err := s.local.Prepare(ctx, request)
	if err != nil {
		return Result{}, 0, err
	}
	defer prepared.Close()
	up, down := newPipe(), newPipe()
	here, there := end{in: down, out: up}, end{in: up, out: down}
	connection := &cable{end: here, sides: s}
	stop := context.AfterFunc(ctx, here.close)
	defer stop()
	served := make(chan error, 1)
	go func() {
		served <- s.remote.Serve(ctx, there)
		there.close()
	}()
	result, err := prepared.Run(ctx, connection)
	here.close()
	if serveErr := <-served; err == nil && serveErr != nil {
		err = fmt.Errorf("the remote side: %w", serveErr)
	}
	return result, connection.steps, err
}

func (s *sides) sync(request Request) Result {
	s.t.Helper()
	result, _, err := s.exchange(request)
	if err != nil {
		s.t.Fatal(err)
	}
	return result
}

func (s *sides) expect(name, folder, want string) {
	s.t.Helper()
	if got := list(s.t, folder); got != want {
		s.t.Fatalf("%s: got  %s\nwant %s", name, got, want)
	}
}

func TestExchangeCopiesTheFolderAsItIs(t *testing.T) {
	s := newSides(t, "a=1 sub/b=2 empty/ .env.example=x run.sh=go sub/.gitkeep= .git/config=secret")
	here, there := s.local.Folder, s.remote.Folder()
	if err := os.Chmod(filepath.Join(here, "run.sh"), 0755); err != nil {
		t.Fatal(err)
	}
	// The links come before what they lead to.
	for _, name := range []string{"again", "link", "outside", "parent", "sub/up"} {
		target := map[string]string{"again": "parent", "link": "sub/b", "outside": "/nowhere", "parent": "sub", "sub/up": "../a"}[name]
		if err := os.Symlink(target, filepath.Join(here, name)); err != nil {
			t.Fatal(err)
		}
	}
	permissions := runtime.GOOS != "windows"
	if permissions {
		if err := os.Chmod(filepath.Join(here, "sub"), 0555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(filepath.Join(here, "sub"), 0755)
			_ = os.Chmod(filepath.Join(there, "sub"), 0755)
		})
	}
	result := s.sync(Request{})
	if result.Received != 0 || len(result.Kept) != 0 || result.Sent < 5 {
		t.Fatalf("%+v", result)
	}
	want := strings.Replace(list(t, here), ".git/ .git/config=secret ", "", 1)
	s.expect("first exchange", there, want)
	if data, err := os.ReadFile(filepath.Join(there, "again", "b")); err != nil || string(data) != "2" {
		t.Fatalf("through two links: %q %v", data, err)
	}
	for _, name := range []string{"run.sh", "sub", "sub/b"} {
		a, errA := os.Stat(filepath.Join(here, name))
		b, errB := os.Stat(filepath.Join(there, name))
		if errA != nil || errB != nil || a.Mode() != b.Mode() || !a.IsDir() && !a.ModTime().Equal(b.ModTime()) {
			t.Fatalf("%s: %v %v %v %v", name, a, b, errA, errB)
		}
	}
	before, err := os.Stat(filepath.Join(there, "a"))
	if err != nil {
		t.Fatal(err)
	}
	if result := s.sync(Request{}); result.Sent != 0 || result.Received != 0 {
		t.Fatalf("an unchanged folder moved files: %+v", result)
	}
	// Files in a read-only directory can change too.
	if permissions {
		if err := os.Chmod(filepath.Join(here, "sub"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	put(t, here, "sub/b=22")
	if result := s.sync(Request{}); result.Sent != 1 {
		t.Fatalf("%+v", result)
	}
	after, err := os.Stat(filepath.Join(there, "a"))
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("an unchanged file was written again", err)
	}
	if data, err := os.ReadFile(filepath.Join(there, "sub/b")); err != nil || string(data) != "22" {
		t.Fatal(string(data), err)
	}
}

// TestExchangeCopiesEveryKindOfProject compares the content, permissions, links,
// empty directories and times of projects with and without Git.
func TestExchangeCopiesEveryKindOfProject(t *testing.T) {
	git := testGit(t)
	files := ".gitignore=ignored ignored=1 a=1 run.sh=x empty/ app/devtools.toml=1 app/secret=1 app/secret.txt=1 secret=1"
	commit := func(folder string) {
		git(folder, "init", "--quiet")
		git(folder, "add", "--all")
		git(folder, "commit", "--quiet", "--message", "start")
	}
	const own = ".gitignore=ignored a=1 app/ app/devtools.toml=1 app/secret=1 app/secret.txt=1 empty/ run.sh=x secret=1"
	for _, test := range []struct {
		name, want string
		rules      Rules
		build      func(folder string) string
	}{
		{"no Git", "a=1 app/ app/devtools.toml=1 app/secret=1 app/secret.txt=1 empty/ ignored=1 run.sh=x secret=1", Rules{Exclude: []string{".gitignore"}}, func(folder string) string { return folder }},
		{"repository", own, Rules{}, func(folder string) string {
			commit(folder)
			return folder
		}},
		{"project below the repository", strings.Replace(own, " app/secret=1", "", 1), Rules{Exclude: []string{"/secret"}, ExcludeRoot: "app"}, func(folder string) string {
			commit(folder)
			return folder
		}},
		{"worktree", "+ .gitignore=ignored a=1 app/ app/devtools.toml=1 app/secret=1 app/secret.txt=1 run.sh=x secret=1", Rules{}, func(folder string) string {
			commit(folder)
			other := filepath.Join(filepath.Dir(folder), "worktree")
			git(folder, "worktree", "add", "--quiet", "-b", "other", other)
			put(t, other, "+=1 ignored=1")
			return other
		}},
		{"repositories below a repository", ".gitignore=ignored .gitmodules= a=1 app/ app/devtools.toml=1 app/secret=1 app/secret.txt=1 empty/ inner/ inner/.gitignore=a inner/b=1 run.sh=x secret=1 sub/ sub/c=1", Rules{}, func(folder string) string {
			source := filepath.Join(filepath.Dir(folder), "source")
			put(t, source, "c=1")
			commit(source)
			put(t, folder, "inner/.gitignore=a inner/a=1 inner/b=1")
			commit(filepath.Join(folder, "inner"))
			git(folder, "init", "--quiet")
			git(folder, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", source, "sub")
			// The text of the file holds a path of this test.
			put(t, folder, ".gitmodules= sub/ignored=1")
			git(filepath.Join(folder, "sub"), "config", "core.excludesFile", "")
			put(t, filepath.Join(folder, "sub"), "-ignored")
			return folder
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newSides(t, files)
			s.local.Folder = test.build(s.local.Folder)
			here := s.local.Folder
			if err := os.Chmod(filepath.Join(here, "run.sh"), 0755); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" {
				if err := os.Symlink("a", filepath.Join(here, "link")); err != nil {
					t.Fatal(err)
				}
				test.want = strings.Replace(test.want, " run.sh=x", " link>a run.sh=x", 1)
			}
			before := describeFolder(t, here)
			want := strings.Replace(test.want, "+ ", "+=1 ", 1)
			if result := s.sync(Request{Rules: test.rules}); len(result.Kept)+len(result.Left)+result.Received != 0 {
				t.Fatalf("%+v", result)
			}
			s.expect("there", s.remote.Folder(), want)
			if after := describeFolder(t, here); after != before {
				t.Fatalf("the folder here changed:\n%s\n%s", before, after)
			}
			for line := range strings.Lines(describeFolder(t, s.remote.Folder())) {
				if !strings.Contains(before, line) {
					t.Fatalf("%q differs here:\n%s", line, before)
				}
			}
			put(t, here, "-a -app")
			s.sync(Request{Rules: test.rules})
			if exists(filepath.Join(s.remote.Folder(), "a")) || exists(filepath.Join(s.remote.Folder(), "app")) {
				t.Fatal("deleted files are still there")
			}
		})
	}
}

// describeFolder lists everything outside .git with permissions and times.
func describeFolder(t *testing.T, folder string) string {
	t.Helper()
	result := strings.Builder{}
	err := filepath.WalkDir(folder, func(path string, item fs.DirEntry, err error) error {
		if err != nil || path == folder {
			return err
		}
		if item.Name() == ".git" {
			if item.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := item.Info()
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(folder, path)
		fmt.Fprintf(&result, "%s %s", filepath.ToSlash(name), info.Mode())
		if info.Mode().IsRegular() {
			fmt.Fprintf(&result, " %d %d", info.Size(), info.ModTime().UnixNano())
		}
		result.WriteByte('\n')
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result.String()
}

func TestPrepareStopsBeforeAConnection(t *testing.T) {
	s := newSides(t, "a=1")
	prepare := func(rules Rules) error {
		prepared, err := s.local.Prepare(t.Context(), Request{Rules: rules})
		if err == nil {
			prepared.Close()
		}
		return err
	}
	if err := prepare(Rules{}); !errors.Is(err, ErrExcludeMissing) {
		t.Fatal(err)
	}
	for _, rules := range []Rules{{Exclude: []string{}}, {Repositories: []Repository{{}}}} {
		if err := prepare(rules); err != nil {
			t.Fatal(err)
		}
	}
	put(t, s.local.Folder, ".git=file")
	if err := prepare(Rules{}); err != nil {
		t.Fatal(err)
	}
}

func TestExchangeBringsBackWhatTheCommandChanged(t *testing.T) {
	s := newSides(t, "changed=1 deleted=1 moved=1 mine=1 both=1 gone-there=1 d/x=1")
	s.sync(Request{})
	put(t, s.remote.Folder(), "changed=2 -deleted -moved sub/moved=1 both=there -gone-there new/empty/ -d")
	put(t, s.local.Folder, "mine=2 both=here gone-there=2")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Join(s.remote.Folder(), "changed"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	result := s.sync(Request{})
	want := "both=here changed=2 gone-there=2 mine=2 new/ new/empty/ sub/ sub/moved=1"
	s.expect("here", s.local.Folder, want)
	s.expect("there", s.remote.Folder(), want)
	if len(result.Kept) != 2 || result.Kept[0].Path != "both" || result.Kept[1].Path != "gone-there" || result.Kept[1].Saved != "" {
		t.Fatalf("%+v", result)
	}
	if data, err := os.ReadFile(result.Kept[0].Saved); err != nil || string(data) != "there" {
		t.Fatal(string(data), err)
	}
	// changed, deleted, moved, sub/moved and d/x
	if result.Received != 5 || result.Sent != 3 {
		t.Fatalf("%+v", result)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(filepath.Join(s.local.Folder, "changed")); err != nil || info.Mode().Perm() != 0755 {
			t.Fatal(info, err)
		}
	}
	if result := s.sync(Request{}); result.Sent+result.Received+len(result.Kept) != 0 {
		t.Fatalf("the exchange did not settle: %+v", result)
	}
}

func TestExchangeLeavesIgnoredContentAlone(t *testing.T) {
	git := Rules{Repositories: []Repository{{}}}
	s := newSides(t, ".gitignore=node_modules/ a=1 node_modules/x=here pkg/a=1 pkg/node_modules/y=here old.log=1")
	s.sync(Request{Rules: git})
	s.expect("ignored files were sent", s.remote.Folder(), ".gitignore=node_modules/ a=1 old.log=1 pkg/ pkg/a=1")
	put(t, s.remote.Folder(), "node_modules/x=there node_modules/z=there pkg/node_modules/y=there")
	s.sync(Request{Rules: git})
	s.expect("here", s.local.Folder, ".gitignore=node_modules/ a=1 node_modules/ node_modules/x=here old.log=1 pkg/ pkg/a=1 pkg/node_modules/ pkg/node_modules/y=here")
	s.expect("there", s.remote.Folder(), ".gitignore=node_modules/ a=1 node_modules/ node_modules/x=there node_modules/z=there old.log=1 pkg/ pkg/a=1 pkg/node_modules/ pkg/node_modules/y=there")

	// A file that is ignored now leaves the copy but stays here, also when the
	// pattern comes from remote.exclude.
	excluded := git
	excluded.Exclude = []string{"*.log"}
	s.sync(Request{Rules: excluded})
	if exists(filepath.Join(s.remote.Folder(), "old.log")) || !exists(filepath.Join(s.local.Folder, "old.log")) {
		t.Fatal("a file that is no longer sent was treated wrongly")
	}
	// A directory that no longer exists here takes its leftovers with it.
	put(t, s.local.Folder, "-pkg")
	s.sync(Request{Rules: excluded})
	s.expect("removed directory", s.remote.Folder(), ".gitignore=node_modules/ a=1 node_modules/ node_modules/x=there node_modules/z=there")
	if result := s.sync(Request{Rules: excluded}); result.Sent+result.Received != 0 || exists(filepath.Join(s.local.Folder, "pkg")) {
		t.Fatalf("the removed directory came back: %+v", result)
	}
	// A pattern added by the command does not delete the file here.
	put(t, s.remote.Folder(), ".gitignore=a")
	s.sync(Request{Rules: excluded})
	if !exists(filepath.Join(s.local.Folder, "a")) {
		t.Fatal("a pattern from the remote side deleted a file here")
	}
}

func TestExchangeInputsGoOneWay(t *testing.T) {
	rules := Rules{Exclude: []string{"/secret/", "/cert.pem"}}
	s := newSides(t, "a=1 secret/key=1 secret/other=1 cert.pem=1")
	first := Request{Rules: rules, Inputs: []string{"secret/key", "cert.pem"}, Declared: []string{"secret/key", "cert.pem"}}
	s.sync(first)
	s.expect("inputs", s.remote.Folder(), "a=1 cert.pem=1 secret/ secret/key=1")
	put(t, s.remote.Folder(), "secret/key=changed secret/made=there")
	if result := s.sync(Request{Rules: rules, Declared: first.Declared}); result.Received != 0 {
		t.Fatalf("%+v", result)
	}
	s.expect("another command keeps declared inputs", s.remote.Folder(), "a=1 cert.pem=1 secret/ secret/key=changed secret/made=there")
	s.sync(first)
	s.expect("an input is sent again when it differs", s.remote.Folder(), "a=1 cert.pem=1 secret/ secret/key=1 secret/made=there")
	s.expect("inputs stay as they are here", s.local.Folder, "a=1 cert.pem=1 secret/ secret/key=1 secret/other=1")
	s.sync(Request{Rules: rules, Inputs: []string{"secret"}, Declared: []string{"secret"}})
	s.expect("a directory and an undeclared input", s.remote.Folder(), "a=1 secret/ secret/key=1 secret/made=there secret/other=1")
	s.sync(Request{Rules: rules})
	s.expect("nothing is declared", s.remote.Folder(), "a=1 secret/ secret/made=there")

	var missing *InputMissingError
	if _, _, err := s.exchange(Request{Rules: rules, Inputs: []string{"secret/none"}}); !errors.As(err, &missing) || missing.Path != "secret/none" {
		t.Fatal(err)
	}
	for _, path := range []string{"../x", "/etc/passwd", ".git/config", ""} {
		if _, _, err := s.exchange(Request{Rules: rules, Inputs: []string{path}}); err == nil {
			t.Fatalf("accepted %q", path)
		}
	}
}

func TestExchangeMakesOutputsEqual(t *testing.T) {
	rules := Rules{Exclude: []string{"/dist/", "/cache/", "/report"}}
	s := newSides(t, "a=1 dist/old=1 dist/same=1 cache/x=here")
	request := Request{Rules: rules, Outputs: []string{"dist", "report", "cache"}}
	s.sync(Request{Rules: rules})
	s.remote.Started = s.remote.Existing(request.Outputs)
	put(t, s.remote.Folder(), "dist/new=1 dist/same=1 dist/deep/er=1 report=ok")
	result := s.sync(request)
	s.expect("outputs", s.local.Folder, "a=1 cache/ cache/x=here dist/ dist/deep/ dist/deep/er=1 dist/new=1 dist/same=1 report=ok")
	if !slices.Equal(result.Outputs, []string{"dist", "report"}) || result.Received != 0 {
		t.Fatalf("%+v", result)
	}
	if result := s.sync(request); len(result.Outputs) != 0 {
		t.Fatalf("equal outputs moved again: %+v", result)
	}
	// An output that the command deletes goes away here as well.
	s.remote.Started = s.remote.Existing(request.Outputs)
	put(t, s.remote.Folder(), "-dist")
	put(t, s.local.Folder, "dist/new=edited")
	if result := s.sync(request); !slices.Equal(result.Outputs, []string{"dist"}) {
		t.Fatalf("%+v", result)
	}
	s.expect("deleted output", s.local.Folder, "a=1 cache/ cache/x=here report=ok")

	// A source file below an output follows the rules for source files.
	s = newSides(t, "out/kept=1 out/x=1")
	rules = Rules{Exclude: []string{"/out/*", "!/out/kept"}}
	request = Request{Rules: rules, Outputs: []string{"out"}}
	s.sync(Request{Rules: rules})
	s.remote.Started = s.remote.Existing(request.Outputs)
	put(t, s.remote.Folder(), "out/kept=there out/made=1")
	put(t, s.local.Folder, "out/kept=here")
	result = s.sync(request)
	s.expect("source file in an output", s.local.Folder, "out/ out/kept=here out/made=1")
	if len(result.Kept) != 1 || result.Kept[0].Path != "out/kept" {
		t.Fatalf("%+v", result)
	}
}

func TestExchangeOpensRepositoriesThatItFinds(t *testing.T) {
	s := newSides(t, ".git/HEAD= .gitignore=ignored a=1 inner/.git/HEAD= inner/a=1 inner/b=1 inner/skip=1 ignored/sub/.git=x ignored/sub/c=1 ignored/sub/d=1 ignored/e=1 x=1 x2=1")
	var mu sync.Mutex
	opened := []string{}
	rules := Rules{Open: func(root string) (Repository, []string, error) {
		mu.Lock()
		defer mu.Unlock()
		opened = append(opened, root)
		switch root {
		case "":
			return Repository{Patterns: []byte("x\nx2\n")}, []string{"a", "x", "ignored/sub", "deleted"}, nil
		case "inner":
			return Repository{Root: root, Patterns: []byte("b\nskip\n")}, []string{"b"}, nil
		default:
			return Repository{Root: root, Patterns: []byte("d\n")}, nil, nil
		}
	}}
	seen := map[string]bool{}
	settled := func(side, folder string) func(Files) {
		return func(files Files) {
			mu.Lock()
			defer mu.Unlock()
			for _, path := range []string{"a", "x", "inner/b", "ignored/sub/c"} {
				info, err := os.Lstat(filepath.Join(folder, filepath.FromSlash(path)))
				if stamp, _, found := files.Stamp(path); err != nil || !found || stamp != StampOf(info) {
					t.Errorf("%s: %s: %+v %v %v", side, path, stamp, found, err)
				}
				seen[side+path] = true
			}
		}
	}
	s.local.Settled, s.remote.Settled = settled("here ", s.local.Folder), settled("there ", s.remote.Folder())
	const want = ".gitignore=ignored a=1 ignored/ ignored/sub/ ignored/sub/c=1 inner/ inner/a=1 inner/b=1 x=1"
	for range 2 {
		s.sync(Request{Rules: rules})
		s.expect("there", s.remote.Folder(), want)
	}
	slices.Sort(opened)
	if got := fmt.Sprint(opened); got != "[  ignored/sub ignored/sub inner inner]" || len(seen) != 8 {
		t.Fatalf("opened %s, settled %v", got, seen)
	}
}

func TestExchangeSendsTrackedFilesThatAPatternMatches(t *testing.T) {
	s := newSides(t, ".gitignore=ignored ignored/tracked=1 ignored/other=1 x=1")
	rules := Rules{Repositories: []Repository{{Patterns: []byte("x\n")}}, Tracked: []string{"ignored/tracked", "missing"}}
	s.sync(Request{Rules: rules})
	s.expect("tracked", s.remote.Folder(), ".gitignore=ignored ignored/ ignored/tracked=1")
	put(t, s.remote.Folder(), "ignored/tracked=2 ignored/made=1")
	s.remote.Tracked = func([]Repository) ([]string, error) { return []string{"ignored/tracked"}, nil }
	s.sync(Request{Rules: rules})
	s.expect("tracked change", s.local.Folder, ".gitignore=ignored ignored/ ignored/other=1 ignored/tracked=2 x=1")
	rules.Exclude = []string{"tracked"}
	s.sync(Request{Rules: rules})
	if exists(filepath.Join(s.remote.Folder(), "ignored/tracked")) {
		t.Fatal("remote.exclude does not apply to a tracked file")
	}
}

func TestExchangeNeverWritesOutsideTheFolder(t *testing.T) {
	s := newSides(t, "d/x=1 a=1")
	outside := testfs.TempDir(t)
	put(t, outside, "x=outside")
	s.sync(Request{})
	// The directory here became a link after the last exchange.
	put(t, s.local.Folder, "-d")
	if err := os.Symlink(outside, filepath.Join(s.local.Folder, "d")); err != nil {
		t.Fatal(err)
	}
	put(t, s.remote.Folder(), "d/x=there d/new=there")
	result := s.sync(Request{})
	s.expect("outside", outside, "x=outside")
	if len(result.Kept) != 2 {
		t.Fatalf("%+v", result)
	}
	// The remote copy follows, and a later command cannot write through it here.
	s.expect("there", s.remote.Folder(), "a=1 d>"+outside)

	for _, path := range []string{"../escape", ".git/hooks/pre-commit", "/etc/x"} {
		answer := state{Changed: Entries{{Path: path, Kind: File}}}
		if answer.check() == nil {
			t.Fatalf("accepted %q from the remote side", path)
		}
	}
	if (state{Changed: Entries{{Path: "b", Kind: File}, {Path: "a", Kind: File}}}).check() == nil {
		t.Fatal("accepted unsorted entries")
	}
}

// TestInterruptedExchangeCompletes cuts the connection at every step. Nothing
// is lost, and the next exchange finishes the work without a false conflict.
func TestInterruptedExchangeCompletes(t *testing.T) {
	request := Request{Rules: Rules{Exclude: []string{"/in", "/out/"}}, Inputs: []string{"in"}, Declared: []string{"in"}, Outputs: []string{"out"}}
	build := func(t *testing.T) *sides {
		s := newSides(t, "changed=1 deleted-there=1 deleted-here=1 mine=1 both=1 in=1 keep/x=1")
		s.sync(request)
		put(t, s.remote.Folder(), "changed=2 -deleted-there both=there new/file="+noise(1, 9000)+" out/result=1")
		put(t, s.local.Folder, "mine="+noise(2, 9000)+" -deleted-here both=here in=2 added/file=1")
		return s
	}
	done := build(t)
	_, steps, err := done.exchange(request)
	if err != nil {
		t.Fatal(err)
	}
	want, wantRemote := list(t, done.local.Folder), list(t, done.remote.Folder())
	if steps < 40 {
		t.Fatalf("only %d steps", steps)
	}
	for cut := 1; cut <= steps; cut++ {
		s := build(t)
		s.cut = cut
		first, used, err := s.exchange(request)
		if err == nil {
			// How much one read returns differs from run to run.
			if used < cut {
				break
			}
			t.Fatalf("step %d: the cut connection was not noticed", cut)
		}
		s.cut = 0
		second, _, err := s.exchange(request)
		if err != nil {
			t.Fatalf("step %d: %v", cut, err)
		}
		s.expect(fmt.Sprintf("here after step %d", cut), s.local.Folder, want)
		s.expect(fmt.Sprintf("there after step %d", cut), s.remote.Folder(), wantRemote)
		for _, kept := range append(first.Kept, second.Kept...) {
			if kept.Path != "both" {
				t.Fatalf("step %d: false conflict for %s", cut, kept.Path)
			}
		}
		if len(first.Kept)+len(second.Kept) == 0 {
			t.Fatalf("step %d: the real conflict was not reported", cut)
		}
		if left, _ := filepath.Glob(filepath.Join(s.remote.Directory, "incoming*")); len(left) != 0 {
			t.Fatalf("step %d: %v was left behind", cut, left)
		}
	}
}

// TestExchangeAfterAKilledOne starts from what a process leaves behind that ended
// after it noted what to apply here, and before it applied all of it.
// TestFilesInUse replaces and removes files that another program has open for a
// moment. Windows does not allow that meanwhile.
func TestFilesInUse(t *testing.T) {
	s := newSides(t, "changed=1 gone=2 same=3")
	s.sync(Request{})
	files := s.remote.Folder()
	put(t, files, "changed=there -gone")
	put(t, s.local.Folder, "same=here")
	for _, path := range []string{filepath.Join(s.local.Folder, "changed"), filepath.Join(s.local.Folder, "gone"), filepath.Join(files, "same")} {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			if err := os.Remove(path); err == nil {
				t.Fatal("an open file could be removed")
			}
		}
		time.AfterFunc(300*time.Millisecond, func() { _ = file.Close() })
	}
	s.sync(Request{})
	s.expect("here", s.local.Folder, "changed=there same=here")
	s.expect("there", files, "changed=there same=here")
}

func TestExchangeAfterAKilledOne(t *testing.T) {
	for _, test := range []struct{ name, here, there, want, kept string }{
		{"nothing applied", "", "", "changed=2 new=1", ""},
		{"applied", "changed=2 new=1 -gone", "", "changed=2 new=1", ""},
		{"applied and changed there again", "changed=2 new=1 -gone", "changed=3 -new", "changed=3", ""},
		{"partly applied and changed there again", "changed=2", "changed=3 new=3", "changed=3 new=3", ""},
		{"changed here", "changed=mine new=mine", "", "changed=mine new=mine", "changed new"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newSides(t, "changed=1 gone=1")
			s.sync(Request{})
			put(t, s.remote.Folder(), "changed=2 new=1 -gone")
			scan := newScanner(t.Context(), s.remote.Folder())
			found, err := scan.selected(Rules{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(s.local.Private, "state")
			kept := loadStored(file)
			kept.Writing, kept.Removing = found.entries(), []string{"gone"}
			if err := kept.save(file, false); err != nil {
				t.Fatal(err)
			}
			put(t, s.local.Folder, test.here)
			for _, e := range kept.Writing {
				path := filepath.Join(s.local.Folder, e.Path)
				if data, err := os.ReadFile(path); err == nil && sha256.Sum256(data) == e.Digest {
					// Applied files have the time of the other side.
					if err := os.Chtimes(path, modified(e), modified(e)); err != nil {
						t.Fatal(err)
					}
				}
			}
			put(t, s.remote.Folder(), test.there)
			result := s.sync(Request{})
			paths := []string{}
			for _, item := range result.Kept {
				paths = append(paths, item.Path)
			}
			if got := strings.Join(paths, " "); got != test.kept {
				t.Fatalf("kept %q", got)
			}
			s.expect("here", s.local.Folder, test.want)
			s.expect("there", s.remote.Folder(), test.want)
		})
	}
}

// TestChangesDuringAnExchange edits files on both sides at every step.
func TestChangesDuringAnExchange(t *testing.T) {
	for step := 1; step < 40; step++ {
		s := newSides(t, "changed-there=1 mine=1 quiet=1 gone=1")
		s.sync(Request{})
		put(t, s.remote.Folder(), "changed-there=2 gone=2")
		put(t, s.local.Folder, "mine=2")
		edited := false
		s.each = func(at int) {
			if at == step {
				edited = true
				put(t, s.remote.Folder(), "changed-there=3 mine=there -gone late=1")
				put(t, s.local.Folder, "changed-there=here mine=3 quiet=2")
			}
		}
		first := s.sync(Request{})
		s.each = nil
		second, third := s.sync(Request{}), s.sync(Request{})
		if third.Sent+third.Received+len(third.Kept) != 0 {
			t.Fatalf("step %d: %+v", step, third)
		}
		here, there := list(t, s.local.Folder), list(t, s.remote.Folder())
		if here != there {
			t.Fatalf("step %d: the sides differ: %s and %s", step, here, there)
		}
		if !edited {
			break
		}
		versions := here
		for _, kept := range append(first.Kept, second.Kept...) {
			if kept.Saved != "" {
				data, err := os.ReadFile(kept.Saved)
				if err != nil {
					t.Fatal(err)
				}
				versions += " " + kept.Path + "=" + string(data)
			}
		}
		for _, version := range []string{"changed-there=here", "changed-there=3", "mine=3", "mine=there", "quiet=2", "late=1"} {
			if !strings.Contains(versions+" ", version+" ") {
				t.Fatalf("step %d: %s is lost: %s", step, version, versions)
			}
		}
	}
}

// TestTwoChangesWithinOneTick changes a file between the scan and the exchange so
// shortly after another change that the file system reports the same state.
func TestTwoChangesWithinOneTick(t *testing.T) {
	folder := testfs.TempDir(t)
	path := filepath.Join(folder, "file")
	for _, age := range []time.Duration{0, time.Hour} {
		if err := errors.Join(os.WriteFile(path, []byte("1"), 0644), os.Chtimes(path, time.Time{}, time.Now().Add(-age))); err != nil {
			t.Fatal(err)
		}
		seen, err := newScanner(t.Context(), folder).selected(Rules{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := newApplier(folder, seen, false).unchanged("file"); err != nil {
			t.Fatalf("the unchanged file counts as changed: %v", err)
		}
		if err := os.WriteFile(path, []byte("2"), 0644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		seen[0].stamp = StampOf(info)
		// The file is not read again when it did not change for a while.
		if _, err := newApplier(folder, seen, false).unchanged("file"); errors.Is(err, errChanged) != (age == 0) {
			t.Fatalf("after %v: %v", age, err)
		}
	}
}

// TestRandomExchanges compares both sides after random work and random loss of
// what either side remembers.
func TestRandomExchanges(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	random := rand.New(rand.NewPCG(seed, 7))
	s := newSides(t, "")
	version, settled := 0, ""
	paths := []string{"a", "b", "a/a", "a/b", "b/a", "a/a/a", "c/d/e", "c/d", "한글", "x y"}
	work := func(folder string) {
		for range random.IntN(5) {
			path := filepath.Join(folder, paths[random.IntN(len(paths))])
			if random.IntN(3) == 0 {
				remove(t, path)
				continue
			}
			version++
			_ = os.MkdirAll(filepath.Dir(path), 0755)
			_ = os.WriteFile(path, fmt.Appendf(nil, "v%d", version), 0644)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for round := 0; round < 60 || time.Now().Before(deadline); round++ {
		work(s.local.Folder)
		if exists(s.remote.Folder()) {
			work(s.remote.Folder())
		}
		mine, theirs := list(t, s.local.Folder)+" ", ""
		if exists(s.remote.Folder()) {
			theirs = list(t, s.remote.Folder()) + " "
		}
		lost := random.IntN(12)
		if lost == 0 {
			_ = os.Remove(filepath.Join(s.local.Private, "state"))
		}
		if lost == 1 {
			_ = os.Remove(filepath.Join(s.remote.Directory, "state"))
		}
		result := s.sync(Request{})
		here, there := list(t, s.local.Folder), list(t, s.remote.Folder())
		if here != there {
			t.Fatalf("seed %d round %d: %s and %s", seed, round, here, there)
		}
		versions := here + " "
		for _, kept := range result.Kept {
			if kept.Saved != "" {
				data, _ := os.ReadFile(kept.Saved)
				versions += "=" + string(data) + " "
			}
		}
		// A file made since the last exchange, or left alone on both sides, is
		// in the folder or saved next to it.
		for word := range strings.FieldsSeq(mine + theirs) {
			_, content, file := strings.Cut(word, "=")
			fresh := !strings.Contains(settled, "="+content+" ")
			alone := strings.Contains(mine, "="+content+" ") && strings.Contains(theirs, "="+content+" ")
			if file && (fresh || alone) && !strings.Contains(versions, "="+content+" ") {
				t.Fatalf("seed %d round %d: %s is lost\nhere: %s\nthere: %s\nafter: %s\n%+v", seed, round, word, mine, theirs, here, result.Kept)
			}
		}
		settled = here + " "
		if again := s.sync(Request{}); again.Sent+again.Received+len(again.Kept) != 0 {
			t.Fatalf("seed %d round %d: the exchange did not settle: %+v", seed, round, again)
		}
	}
}

func TestOneExchangeAtATime(t *testing.T) {
	s := newSides(t, "a=1")
	s.sync(Request{})
	var waited sync.WaitGroup
	waiting := make(chan struct{}, 8)
	s.local.Waiting = func() { waiting <- struct{}{} }
	for i := range 4 {
		waited.Go(func() {
			other := *s
			put(t, s.local.Folder, fmt.Sprintf("file%d=%d", i, i))
			if _, _, err := other.exchange(Request{}); err != nil {
				t.Error(err)
			}
		})
	}
	waited.Wait()
	s.sync(Request{})
	s.expect("there", s.remote.Folder(), "a=1 file0=0 file1=1 file2=2 file3=3")
}

func TestFailureOnTheRemoteSideIsReported(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs permissions that bind this user")
	}
	s := newSides(t, "a=1 d/x=1")
	s.sync(Request{})
	if err := os.Chmod(filepath.Join(s.remote.Folder(), "d"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(s.remote.Folder(), "d"), 0700) })
	_, _, err := s.exchange(Request{})
	var path *PathError
	if !errors.As(err, &path) || !path.Remote || path.Path != "d" || strings.Contains(path.Err.Error(), s.remote.Directory) {
		t.Fatalf("%v", err)
	}
	// Files that cannot be read and are ignored by now do not count as deleted.
	put(t, s.remote.Folder(), ".gitignore=d")
	_, _, err = s.exchange(Request{Rules: Rules{Repositories: []Repository{{}}}})
	if !errors.As(err, &path) || !path.Remote || path.Path != "d/x" {
		t.Fatalf("%v", err)
	}
	s.expect("here", s.local.Folder, "a=1 d/ d/x=1")
	put(t, s.remote.Folder(), "-.gitignore")
	// A private directory that is full or read-only stops before a change.
	if err := os.Chmod(filepath.Join(s.remote.Folder(), "d"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, s.local.Folder, "a="+strings.Repeat("x", 3_000_000))
	if err := os.Chmod(s.remote.Directory, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.remote.Directory, 0700) })
	if _, _, err := s.exchange(Request{}); !errors.As(err, &path) || !path.Remote {
		t.Fatalf("%v", err)
	}
	s.expect("there", s.remote.Folder(), "a=1 d/ d/x=1")
}

func TestExchangeKeepsUnusualNames(t *testing.T) {
	s := newSides(t, "")
	names := traitsOf(t)
	files := "-dash=1 %7E=1 {a,b}=1 $HOME=1 ..two=1 .gitkeep=1 \u00e9=1"
	if !names.TextOnly {
		files += " \xff/\xfe=1"
	}
	if runtime.GOOS != "windows" {
		files += " a\\b=1 c:d=1 x*=1 \x01=1"
	}
	// put reads a leading dash as a deletion.
	for word := range strings.FieldsSeq(files) {
		put(t, s.local.Folder, "./"+word)
	}
	s.sync(Request{})
	if here, there := list(t, s.local.Folder), list(t, s.remote.Folder()); here != there || len(strings.Fields(here)) < 7 {
		t.Fatalf("%q and %q", here, there)
	}
	if result := s.sync(Request{}); result.Sent+result.Received+len(result.Kept)+len(result.Left) != 0 {
		t.Fatalf("%+v", result)
	}
}

func traitsOf(t *testing.T) traits {
	t.Helper()
	names, err := probe(testfs.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// TestExchangeChangesOnlyTheCase renames in letter case on both sides.
func TestExchangeChangesOnlyTheCase(t *testing.T) {
	rules := Rules{Exclude: []string{"cache"}}
	s := newSides(t, "readme=1 src/a=1 src/cache=here other/a=1")
	s.sync(Request{Rules: rules})
	put(t, s.remote.Folder(), "src/cache=there")
	rename := func(folder, from, to string) {
		t.Helper()
		if err := os.Rename(filepath.Join(folder, from), filepath.Join(folder, to)); err != nil {
			t.Fatal(err)
		}
	}
	settled := func(name string) {
		t.Helper()
		first := s.sync(Request{Rules: rules})
		second := s.sync(Request{Rules: rules})
		if len(first.Kept)+len(first.Left)+second.Sent+second.Received+len(second.Kept)+len(second.Left) != 0 {
			t.Fatalf("%s: %+v then %+v", name, first, second)
		}
	}
	rename(s.local.Folder, "readme", "README")
	rename(s.local.Folder, "src", "Src")
	settled("renamed here")
	s.expect("here", s.local.Folder, "README=1 Src/ Src/a=1 Src/cache=here other/ other/a=1")
	// The old directory is gone here, so its leftovers are gone there.
	s.expect("there", s.remote.Folder(), "README=1 Src/ Src/a=1 other/ other/a=1")
	rename(s.remote.Folder(), "other", "OTHER")
	rename(s.remote.Folder(), "README", "readme")
	put(t, s.local.Folder, "other/cache=here")
	settled("renamed there")
	if traitsOf(t).FoldCase {
		s.expect("here", s.local.Folder, "OTHER/ OTHER/a=1 OTHER/cache=here Src/ Src/a=1 Src/cache=here readme=1")
	} else {
		s.expect("here", s.local.Folder, "OTHER/ OTHER/a=1 Src/ Src/a=1 Src/cache=here other/ other/cache=here readme=1")
	}
}

// TestNamesThatOnlyTheRemoteSideTellsApart brings nothing back in place of
// another file.
func TestNamesThatOnlyTheRemoteSideTellsApart(t *testing.T) {
	if !traitsOf(t).FoldCase {
		t.Skip("this file system tells both names apart")
	}
	folder := testfs.TempDir(t)
	put(t, folder, "readme=1 src/a=1")
	seen, err := newScanner(context.Background(), folder).selected(Rules{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	received := filepath.Join(testfs.TempDir(t), "0")
	for _, force := range []bool{false, true} {
		a := newApplier(folder, seen, false)
		for _, e := range []Entry{{Path: "README", Kind: File}, {Path: "Src", Kind: Directory, Mode: 0700}, {Path: "Src/b", Kind: File}} {
			put(t, filepath.Dir(received), "0=2")
			if err := a.write(e, received, force); !errors.Is(err, errName) {
				t.Fatalf("%s: %v", e.Path, err)
			}
		}
		if err := a.finish(); err != nil {
			t.Fatal(err)
		}
	}
	if got := list(t, folder); got != "readme=1 src/ src/a=1" {
		t.Fatal(got)
	}
}

// TestWrittenEntriesReadBackTheSame also covers file systems that store other
// permissions or a coarser time than they were given.
func TestWrittenEntriesReadBackTheSame(t *testing.T) {
	folder, received := testfs.TempDir(t), testfs.TempDir(t)
	want := Entries{
		{Path: "d", Kind: Directory, Mode: 0711},
		{Path: "d/run", Kind: File, Mode: 0755, Size: 1, Time: 1_700_000_000_123_456_789, Digest: sha256.Sum256([]byte("1"))},
		{Path: "plain", Kind: File, Mode: 0640, Size: 1, Time: 1_700_000_000_000_000_001, Digest: sha256.Sum256([]byte("1"))},
	}
	a := newApplier(folder, nil, false)
	for _, e := range want {
		put(t, received, "0=1")
		if err := a.write(e, filepath.Join(received, "0"), false); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.finish(); err != nil {
		t.Fatal(err)
	}
	data, err := a.records().MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var known records
	if err := known.UnmarshalBinary(data); err != nil {
		t.Fatal(err)
	}
	scan := newScanner(context.Background(), folder, known)
	got, err := scan.selected(Rules{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if changed, removed := difference(want, got.entries()); len(changed)+len(removed) != 0 || scan.reads.Load() != 0 {
		t.Fatalf("changed %+v, removed %v, read %d", changed, removed, scan.reads.Load())
	}
}

func TestUnsupportedNamesStopTheExchange(t *testing.T) {
	names := tree("README=1 readme=1 d/ d/caf\u00e9=1 d/cafe\u0301=1 ok=1")
	names = append(names, Entry{Path: "z\xff", Kind: File})
	if got := (traits{}).unsupported(names); len(got) != 0 {
		t.Fatal(got)
	}
	if got := (traits{FoldCase: true}).unsupported(names, tree("OK=1")); !slices.Equal(got, []string{"README", "readme", "ok", "OK"}) {
		t.Fatal(got)
	}
	if got := (traits{FoldCase: true}).unsupported(names); !slices.Equal(got, []string{"README", "readme"}) {
		t.Fatal(got)
	}
	if got := (traits{WindowsNames: true}).unsupported(tree("a:b=1 aux=1 aux.c=1 con.=1 d?/ d?/ok=1 e/COM1=1 ok=1"), Entries{{Path: "a\tb", Kind: File}, {Path: "link", Kind: Link, Target: `a\b`}, {Path: "other", Kind: Link, Target: "a/b"}}); !slices.Equal(got, []string{"a:b", "aux", "con.", "d?", "e/COM1", "a\tb", "link"}) {
		t.Fatalf("%q", got)
	}
	if got := (traits{FoldForm: true, TextOnly: true}).unsupported(names); !slices.Equal(got, []string{"d/cafe\u0301", "d/caf\u00e9", "z\xff"}) {
		t.Fatalf("%q", got)
	}
}
