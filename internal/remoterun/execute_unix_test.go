//go:build !windows

package remoterun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/testfs"
)

// profile sets what the login shell of a host does.
func (b *builder) profile(text string) {
	b.t.Helper()
	if err := os.WriteFile(filepath.Join(b.home, ".profile"), []byte(text+"\n"), 0600); err != nil {
		b.t.Fatal(err)
	}
}

// TestToolsOfTheLogin has Git only on the search path that the login shell sets.
func TestToolsOfTheLogin(t *testing.T) {
	for shell, profile := range map[string]string{"/bin/sh": ".profile", "bash": ".bash_profile", "zsh": ".zprofile"} {
		if path, err := exec.LookPath(shell); err == nil {
			t.Run(filepath.Base(shell), func(t *testing.T) { toolsOfTheLogin(t, path, profile) })
		}
	}
}

func toolsOfTheLogin(t *testing.T, shell, profile string) {
	b, p := newBuilder(t), repository(t)
	b.env = append(b.env, "SHELL="+shell)
	link := func(directory string, names ...string) {
		if err := os.MkdirAll(directory, 0755); err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			path, err := exec.LookPath(name)
			if err == nil {
				err = os.Symlink(path, filepath.Join(directory, name))
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	link(filepath.Join(b.home, "few"), "sh", "cat", "ls")
	link(filepath.Join(b.home, "tools/bin"), "git")
	for i, item := range b.env {
		if strings.HasPrefix(item, "PATH=") {
			b.env[i] = "PATH=" + filepath.Join(b.home, "few")
		}
	}
	b.profile(`echo welcome; echo careful >&2; export PATH="$HOME/tools/bin:$PATH" GREETING=hello`)
	if err := os.Rename(filepath.Join(b.home, ".profile"), filepath.Join(b.home, profile)); err != nil {
		t.Fatal(err)
	}
	result, output, diagnostic, err := execute(t, b, p, script(`git log --format=%s; echo $GREETING`), nil)
	if err != nil || result.Sent.Git.MissingThere != "" || output != "one\nhello\n" || diagnostic != "" {
		t.Fatalf("%+v %v\n%q\n%q", result, err, output, diagnostic)
	}
}

func TestLoginsThatFail(t *testing.T) {
	for _, test := range []struct{ name, profile, shell, want string }{
		{"the profile ends", "echo broken >&2; exit 3", "/bin/sh", "the login shell ended with exit status 3: broken"},
		{"no shell", "", "/no/shell", "the login shell does not start"},
	} {
		t.Run(test.name, func(t *testing.T) {
			b, p := newBuilder(t), folder(t)
			b.profile(test.profile)
			b.env = append(b.env, "SHELL="+test.shell)
			result, output, _, err := execute(t, b, p, script("echo not reached"), nil)
			if err == nil || !strings.Contains(err.Error(), test.want) || result.Started || output != "" {
				t.Fatalf("%+v %v %q", result, err, output)
			}
			b.forgotten()
		})
	}
}

// TestStoppedBeforeTheStart presses Ctrl-C while the login shell still works.
func TestStoppedBeforeTheStart(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	b.profile("sleep 5")
	c := script("touch ran")
	run, err := p.Prepare(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	ctx, cancel := context.WithCancelCause(t.Context())
	connection, err := b.connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, func() { cancel(process.SignalError{Signal: syscall.SIGINT}) })
	began := time.Now()
	result, err := run.Execute(ctx, connection, nil, io.Discard, io.Discard)
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("it took %v", took)
	}
	var signal process.SignalError
	if !errors.As(err, &signal) || result.Started {
		t.Fatalf("%+v %v", result, err)
	}
	b.forgotten()
	if found, _ := filepath.Glob(filepath.Join(b.root(), "work/*/files/*/ran")); len(found) > 0 {
		t.Error("the command ran")
	}
}

// TestReadersThatLeave closes the output of a command that goes on writing.
func TestReadersThatLeave(t *testing.T) {
	run := func(b *builder) string {
		p := folder(t)
		w := plan{Local: b == nil, Project: p.spot(), Arguments: []string{"sh", "-c", "yes; echo $? >&2"}}
		if b != nil {
			w.Home, w.Env = b.home, b.env
		}
		command := program(t, w)
		out, err := command.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		errors := bytes.Buffer{}
		command.Stderr = &errors
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(out, make([]byte, 10)); err != nil {
			t.Fatal(err)
		}
		_ = out.Close()
		_ = command.Wait()
		return fmt.Sprint(command.ProcessState.ExitCode(), " ", errors.String())
	}
	b := newBuilder(t)
	here, there := run(nil), run(b)
	if here != there {
		t.Errorf("here %q, there %q", here, there)
	}
	b.forgotten()
}

// TestDaemons starts a process that leaves the command and keeps its output.
func TestDaemons(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("this system has no setsid")
	}
	b, p := newBuilder(t), folder(t)
	began := time.Now()
	result, output, _, err := execute(t, b, p, script("setsid sleep 20 & echo done"), nil)
	if took := time.Since(began); err != nil || result.Code != 0 || output != "done\n" || took > 5*time.Second {
		t.Fatalf("%+v %v %q after %v", result, err, output, took)
	}
	b.forgotten()
}

func TestPermissionsOfNewFiles(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	before := syscall.Umask(0027)
	defer syscall.Umask(before)
	if _, output, _, err := execute(t, b, p, script("umask; touch made; mkdir -m 755 open"), nil); err != nil || strings.TrimLeft(output, "0") != "27\n" {
		t.Fatalf("%q %v", output, err)
	}
	info, err := os.Stat(filepath.Join(p.Folder, "made"))
	if err != nil || info.Mode().Perm() != 0640 {
		t.Fatal(info, err)
	}
	b.forgotten()
}

// TestLongHome has a home whose sockets have paths that no system allows.
func TestLongHome(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	long := filepath.Join(testfs.TempDir(t), strings.Repeat("long name ", 12), strings.Repeat("x", 90))
	if err := errors.Join(os.MkdirAll(filepath.Dir(long), 0700), os.Rename(b.home, long)); err != nil {
		t.Fatal(err)
	}
	b.env[slices.Index(b.env, "HOME="+b.home)], b.home = "HOME="+long, long
	if result, output, _, err := execute(t, b, p, script("echo $HOME"), nil); err != nil || output != long+"\n" {
		t.Fatalf("%+v %v %q", result, err, output)
	}
	b.forgotten()
}
