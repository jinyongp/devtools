//go:build !windows

package remoterun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/testfs"
	"github.com/jinyongp/devtools/internal/values"
)

// processes lists the programs that run from the home of a host.
func (b *builder) processes() []string {
	output, err := exec.Command("ps", "-A", "-ww", "-o", "args=").Output()
	if err != nil {
		b.t.Fatal(err)
	}
	found := []string{}
	for line := range strings.Lines(string(output)) {
		if strings.Contains(line, b.root()) {
			found = append(found, strings.TrimSpace(line))
		}
	}
	return found
}

// forgotten checks that nothing of a command stays there.
func (b *builder) forgotten() {
	b.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		left, _ := os.ReadDir(filepath.Join(b.root(), "runs"))
		running := b.processes()
		if len(left) == 0 && len(running) == 0 {
			return
		}
		if time.Now().After(deadline) {
			b.t.Fatalf("left there: %v %q", left, running)
		}
	}
}

// profile sets what the login shell of a host does.
func (b *builder) profile(text string) {
	b.t.Helper()
	if err := os.WriteFile(filepath.Join(b.home, ".profile"), []byte(text+"\n"), 0600); err != nil {
		b.t.Fatal(err)
	}
}

func script(text string) Command { return Command{Arguments: []string{"sh", "-c", text}} }

func TestFilesAroundACommand(t *testing.T) {
	b, p := newBuilder(t), repository(t)
	put := func(name, text string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(p.Folder, name)), 0755), os.WriteFile(filepath.Join(p.Folder, name), []byte(text), 0644)); err != nil {
			t.Fatal(err)
		}
	}
	git := func(arguments ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", p.Folder}, arguments...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", arguments, err, output)
		}
		return string(output)
	}
	put(".gitignore", "dist/\n*.pem\nsecret\n")
	put("certs/dev.pem", "key")
	put("secret", "stays here")
	put("dist/old", "goes away")
	put("staged", "1")
	git("add", "staged")
	c := script(`cat certs/dev.pem; ls secret 2>&1 | grep -c "No such"; git status --short; rm -rf dist; mkdir dist; echo new > dist/made; echo more >> file
git -c user.name=b -c user.email=b@example.com commit -qam there; git tag built; exit 4`)
	c.Inputs, c.Declared, c.Outputs = []string{"certs/dev.pem"}, []string{"certs/dev.pem"}, []string{"dist"}
	result, output, diagnostic, err := execute(t, b, p, c, nil)
	if err != nil || result.Code != 4 || output != "key1\nA  staged\n?? .gitignore\n" || diagnostic != "" {
		t.Fatalf("%+v %v\n%q\n%q", result, err, output, diagnostic)
	}
	if got := git("log", "--format=%an %s %D"); got != "b there HEAD -> main, tag: built\na one \n" {
		t.Errorf("history %q", got)
	}
	if got := git("status", "--short"); got != "?? .gitignore\n" {
		t.Errorf("status %q", got)
	}
	if made, err := os.ReadFile(filepath.Join(p.Folder, "dist/made")); err != nil || string(made) != "new\n" {
		t.Errorf("%q %v", made, err)
	}
	if _, err := os.Lstat(filepath.Join(p.Folder, "dist/old")); err == nil {
		t.Error("a deleted output is still here")
	}
	b.forgotten()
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

func TestRefusedCommands(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	c := script("echo not reached")
	c.Tools = map[string]project.Tool{"no-such-tool": {Executable: "no-such-tool"}}
	var missing *RequirementsError
	result, output, _, err := execute(t, b, p, c, nil)
	if !errors.As(err, &missing) || result.Started || output != "" {
		t.Fatalf("%+v %v %q", result, err, output)
	}
	if text := fmt.Sprintf("%+v", missing.Checks); !strings.Contains(text, "no-such-tool") {
		t.Error(text)
	}
	if result, _, _, err = execute(t, b, p, Command{Arguments: []string{"no-such-program"}}, nil); !errors.As(err, &missing) || result.Started {
		t.Fatalf("%+v %v", result, err)
	}
	b.forgotten()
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

// TestStoppedAtAnyTime presses Ctrl-C at many moments around the start. A
// command that did not start, as the user is told, must not have run.
func TestStoppedAtAnyTime(t *testing.T) {
	b := newBuilder(t)
	seen := map[bool]int{}
	for i := range 40 {
		p := folder(t)
		run, err := p.Prepare(t.Context(), script("touch ran; exec sleep 20"))
		if err != nil {
			t.Fatal(err)
		}
		connection, err := b.connect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancelCause(t.Context())
		time.AfterFunc(time.Duration(i)*2*time.Millisecond, func() { cancel(process.SignalError{Signal: syscall.SIGINT}) })
		result, err := run.Execute(ctx, connection, nil, io.Discard, io.Discard)
		run.Close()
		b.forgotten()
		found, _ := filepath.Glob(filepath.Join(b.root(), "work", "*"+run.folder.ID, "files/*/ran"))
		var signal process.SignalError
		// A shell can go on after a signal that came while "touch" ended.
		if !result.Started && (len(found) > 0 || !errors.As(err, &signal)) || result.Started && (err != nil || result.Code != 130 && result.Code != 137) {
			t.Fatalf("after %d ms: %+v, %v, %v", 2*i, result, err, found)
		}
		seen[result.Started]++
	}
	t.Logf("%d started, %d did not", seen[true], seen[false])
}

// TestLostConnection ends the connection while the command runs.
func TestLostConnection(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	ctx := t.Context()
	run, err := p.Prepare(ctx, script("echo started; sleep 0.5; touch finished"))
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	connection, err := b.connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := writer(func([]byte) error { return connection.(*pipe).command.Process.Kill() })
	result, err := run.Execute(ctx, connection, nil, out, io.Discard)
	if !errors.Is(err, ErrUnknown) || !result.Started {
		t.Fatalf("%+v %v", result, err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if found, _ := filepath.Glob(filepath.Join(b.root(), "work/*/files/*/finished")); len(found) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command did not go on")
		}
	}
	// Its result is still there.
	entries, err := os.ReadDir(filepath.Join(b.root(), "runs"))
	if err != nil || len(entries) != 1 || len(b.processes()) != 1 {
		t.Fatal(entries, err, b.processes())
	}
	_ = exec.Command("pkill", "-TERM", "-f", b.root()).Run()
	for len(b.processes()) > 0 {
		time.Sleep(10 * time.Millisecond)
	}
}

type writer func([]byte) error

func (w writer) Write(b []byte) (int, error) { return len(b), w(b) }

// TestReadersThatLeave closes the output of a command that goes on writing.
func TestReadersThatLeave(t *testing.T) {
	run := func(b *builder) string {
		p := folder(t)
		w := plan{Local: b == nil, Project: p, Arguments: []string{"sh", "-c", "yes; echo $? >&2"}}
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

func TestMuchData(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	data := make([]byte, 40<<20)
	random := rand.NewChaCha8([32]byte{})
	_, _ = random.Read(data[:len(data)/2])
	result, output, _, err := execute(t, b, p, Command{Arguments: []string{"cat"}}, bytes.NewReader(data))
	if err != nil || result.Code != 0 || result.Lost != 0 || sha256.Sum256([]byte(output)) != sha256.Sum256(data) {
		t.Fatalf("%+v %v, %d of %d bytes", result, err, len(output), len(data))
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

// TestValuesForSomeoneElse asks for values like a command, without being one.
func TestValuesForSomeoneElse(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	c := script(`printf '%s' "$DEVTOOLS_REMOTE_RUN"; read -r line`)
	asked := atomic.Int32{}
	c.Profile, c.ProfileOf = "shop", func(name string) (string, *protocol.Error) { return name, nil }
	c.Answer = func(context.Context, ValuesRequest) (*values.Snapshot, *protocol.Error) {
		asked.Add(1)
		return nil, protocol.NewError("synthetic", "The values of this test.", 3, nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run, err := p.Prepare(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	connection, err := b.connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in, enter := io.Pipe()
	out, written := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := run.Execute(ctx, connection, in, written, io.Discard)
		_ = written.Close()
		done <- err
	}()
	var m membership
	if err := json.NewDecoder(out).Decode(&m); err != nil {
		t.Fatal(err)
	}
	ask := func(m membership) string {
		t.Helper()
		body, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(runVariable, string(body))
		snapshot, _, failure := elsewhere(ctx, m.storage().Data, "shop", "", true, "")
		if snapshot != nil || failure == nil {
			t.Fatal("values came back")
		}
		return failure.Code
	}
	other := m
	other.Token = strings.Repeat("0", len(m.Token))
	if code := ask(other); code != "remote_values_refused" || asked.Load() != 0 {
		t.Errorf("another token: %s, asked %d times", code, asked.Load())
	}
	other.Token = ""
	if code := ask(other); code != "remote_values_refused" || asked.Load() != 0 {
		t.Errorf("no token: %s, asked %d times", code, asked.Load())
	}
	if code := ask(m); code != "synthetic" || asked.Load() != 1 {
		t.Errorf("the token of the command: %s, asked %d times", code, asked.Load())
	}
	// Other users of the host cannot reach it at all.
	if info, err := os.Stat(m.Directory); err != nil || info.Mode().Perm() != 0700 {
		t.Error(info, err)
	}
	_, _ = io.WriteString(enter, "end\n")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if code := ask(m); code != "remote_values_unavailable" {
		t.Errorf("after the command: %s", code)
	}
	b.forgotten()
}
