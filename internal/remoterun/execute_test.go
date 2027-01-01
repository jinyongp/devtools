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
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
)

// forgotten checks that nothing of a command stays there.
func (b *builder) forgotten() {
	b.t.Helper()
	// A process that nobody connected to ends after a while.
	for deadline := time.Now().Add(firstWait + 10*time.Second); ; time.Sleep(20 * time.Millisecond) {
		left, _ := os.ReadDir(filepath.Join(b.root(), "runs"))
		running := b.processes()
		if len(left) == 0 && len(running) == 0 {
			return
		}
		if time.Now().After(deadline) {
			files, _ := filepath.Glob(filepath.Join(b.root(), "runs", "*", "*"))
			for _, directory := range left {
				known, err := readRecord(home(b.root()).run(directory.Name()))
				b.t.Logf("%s: %+v %v", directory.Name(), known, err)
			}
			b.t.Fatalf("left there: %q %q", files, running)
		}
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

// TestStoppedAtAnyTime presses Ctrl-C at many moments around the start. A
// command that did not start, as the user is told, must not have run.
func TestStoppedAtAnyTime(t *testing.T) {
	b := newBuilder(t)
	seen := map[bool]int{}
	// The first two are not stopped, and tell how long it takes here.
	whole := time.Duration(0)
	for i := range 2 {
		began := time.Now()
		if result, _, _, err := execute(t, b, folder(t), script("touch ran"), nil); err != nil || result.Code != 0 {
			t.Fatalf("%d: %+v %v", i, result, err)
		}
		whole = time.Since(began)
	}
	for i := range 40 {
		p, after := folder(t), whole*time.Duration(i)/30
		run, err := p.Prepare(t.Context(), script("touch ran; exec sleep 20"))
		if err != nil {
			t.Fatal(err)
		}
		connection, err := b.connect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancelCause(t.Context())
		time.AfterFunc(after, func() { cancel(process.SignalError{Signal: syscall.SIGINT}) })
		result, err := run.Execute(ctx, connection, nil, io.Discard, io.Discard)
		run.Close()
		b.forgotten()
		found, _ := filepath.Glob(filepath.Join(b.root(), "work", "*"+run.folder.ID, "files/*/ran"))
		var signal process.SignalError
		// A shell can go on after a signal that came while "touch" ended.
		if !result.Started && (len(found) > 0 || !errors.As(err, &signal)) || result.Started && (err != nil || result.Code != 130 && result.Code != 137) {
			t.Fatalf("after %v: %+v, %v, %v", after, result, err, found)
		}
		seen[result.Started]++
	}
	if t.Logf("%d started, %d did not", seen[true], seen[false]); seen[true] == 0 || seen[false] == 0 {
		t.Error("these moments are not around the start")
	}
}

type writer func([]byte) error

func (w writer) Write(b []byte) (int, error) { return len(b), w(b) }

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
	if err := platformfs.CheckDirectory(m.Directory); err != nil {
		t.Error(err)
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
