package gitsync

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/testfs"
)

// project runs Git in a test folder without the settings of this user.
type project struct {
	t      *testing.T
	folder string
}

func newProject(t *testing.T, options ...string) *project {
	t.Helper()
	r := &project{t: t, folder: filepath.Join(testfs.TempDir(t), "project")}
	if err := os.Mkdir(r.folder, 0700); err != nil {
		t.Fatal(err)
	}
	r.git(append([]string{"init", "--quiet", "--initial-branch=main"}, options...)...)
	return r
}

func TestTop(t *testing.T) {
	p := newProject(t)
	p.write("a/b/x=1")
	for _, folder := range []string{p.folder, filepath.Join(p.folder, "a", "b")} {
		if top, found := Top(folder); !found || top != p.folder {
			t.Fatal(folder, top, found)
		}
	}
	// A damaged .git entry does not hide the repository around it.
	if err := os.WriteFile(filepath.Join(p.folder, "a", ".git"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if top, _ := Top(filepath.Join(p.folder, "a", "b")); top != p.folder {
		t.Fatal(top)
	}
}

// TestIgnores tells projects apart from a repository around them that only keeps
// other files.
func TestIgnores(t *testing.T) {
	p := newProject(t)
	p.write(".gitignore=/[af]* kept/x=1 apart/x=1 forced/x=1")
	p.git("add", ".gitignore", "kept")
	p.git("add", "--force", "forced")
	for folder, want := range map[string]bool{"kept": false, "apart": true, "forced": false} {
		if got := Ignores(t.Context(), p.folder, filepath.Join(p.folder, folder)); got != want {
			t.Errorf("%s: %v", folder, got)
		}
	}
	if Ignores(t.Context(), testfs.TempDir(t), p.folder) {
		t.Error("a folder without a repository ignores nothing")
	}
}

// needs skips a test with an older Git, which lacks what it uses.
func needs(t *testing.T, major, minor int) {
	t.Helper()
	output, err := exec.Command("git", "version").Output()
	if err != nil {
		t.Fatal(err)
	}
	if a, b := versionOf(strings.TrimPrefix(string(output), "git version ")); a < major || a == major && b < minor {
		t.Skipf("Git %d.%d is needed", major, minor)
	}
}

func (r *project) in(folder string) *project {
	return &project{t: r.t, folder: filepath.Join(r.folder, folder)}
}

func (r *project) command(arguments ...string) *exec.Cmd {
	command := exec.Command("git", append([]string{"-C", r.folder}, arguments...)...)
	command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true",
		"GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000")
	return command
}

func (r *project) git(arguments ...string) string {
	r.t.Helper()
	// The oldest supported Git cannot name the first branch by itself.
	for at, argument := range arguments {
		if name, found := strings.CutPrefix(argument, "--initial-branch="); found && arguments[0] == "init" {
			rest := slices.Delete(slices.Clone(arguments), at, at+1)
			r.git(rest...)
			place := r
			if last := rest[len(rest)-1]; len(rest) > 1 && last[0] != '-' {
				place = r.in(last)
			}
			return place.git("symbolic-ref", "HEAD", "refs/heads/"+name)
		}
	}
	output, err := r.command(arguments...).Output()
	if err != nil {
		problem := ""
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			problem = string(exit.Stderr)
		}
		r.t.Fatalf("git %v: %v\n%s%s", arguments, err, output, problem)
	}
	return string(output)
}

func (r *project) try(arguments ...string) error { return r.command(arguments...).Run() }

// write creates files from "path=content" and deletes "-path".
func (r *project) write(files string) {
	r.t.Helper()
	for word := range strings.FieldsSeq(files) {
		path, content, _ := strings.Cut(word, "=")
		var err error
		if gone, deleted := strings.CutPrefix(path, "-"); deleted {
			err = os.RemoveAll(filepath.Join(r.folder, gone))
		} else {
			full := filepath.Join(r.folder, path)
			err = errors.Join(os.MkdirAll(filepath.Dir(full), 0700), os.WriteFile(full, []byte(content+"\n"), 0600))
		}
		if err != nil {
			r.t.Fatal(err)
		}
	}
}

// shared is a directory for all tests together.
var shared string

// realGit skips the program in front of Git on Windows, which starts a second
// one each time.
func realGit() error {
	output, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		return err
	}
	// It is ROOT/SYSTEM/libexec/git-core, and the scripts of Git need ROOT/usr/bin.
	system := filepath.Dir(filepath.Dir(filepath.FromSlash(strings.TrimSpace(string(output)))))
	separator := string(filepath.ListSeparator)
	return os.Setenv("PATH", filepath.Join(system, "bin")+separator+os.Getenv("PATH")+separator+filepath.Join(filepath.Dir(system), "usr", "bin"))
}

func TestMain(m *testing.M) {
	directory, err := os.MkdirTemp("", "gitsync-")
	if err == nil && runtime.GOOS == "windows" {
		err = realGit()
	}
	if err != nil {
		panic(err)
	}
	shared = directory
	config := filepath.Join(directory, ".gitconfig")
	err = os.WriteFile(config, []byte("[user]\n\tname = Test User\n\temail = test@example.invalid\n[core]\n\tautocrlf = false\n[protocol \"file\"]\n\tallow = always\n"), 0600)
	if err != nil {
		panic(err)
	}
	// The settings of this user must not decide, neither here nor there. Older
	// versions of Git only know the home directory.
	for name, value := range map[string]string{"GIT_CONFIG_GLOBAL": config, "HOME": directory, "GIT_CONFIG_NOSYSTEM": "1", "XDG_CONFIG_HOME": directory} {
		if err := os.Setenv(name, value); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(directory)
	os.Exit(code)
}
