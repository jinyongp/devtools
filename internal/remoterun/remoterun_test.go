package remoterun

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/testfs"
)

// The test binary plays devtools on the host, and the program in the terminal
// here.
func TestMain(m *testing.M) {
	// The Git settings of this computer must not matter.
	_, _ = os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull), os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	if text := os.Getenv("TEST_SILENCE"); text != "" {
		silence, _ = time.ParseDuration(text)
	}
	if len(os.Args) > 1 && os.Args[1] == "__remote" {
		if err := Main(context.Background(), os.Args[2:], "1.2.3", "c0ffee", os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "__client" {
		os.Exit(runPlan(os.Args[2]))
	}
	if len(os.Args) > 1 && os.Args[1] == "__session" {
		os.Exit(playSession(os.Args[2:]))
	}
	os.Exit(m.Run())
}

const sender = "0123456789abcdef"

// raceExit takes away the second that the race detector adds to the end of each
// process.
const raceExit = "GORACE=atexit_sleep_ms=0"

// builder is a host. Without a client there is no network in between, and its
// home has a place for devtools with this test in it.
type builder struct {
	t      testing.TB
	home   string
	env    []string
	client *remote.Client
	// server is the SSH server of the host.
	server interface{ Break() }

	mu sync.Mutex
	// sessions are the connections without an SSH server.
	sessions []*os.Process
}

func newBuilder(t testing.TB) *builder {
	t.Helper()
	b := &builder{t: t, home: testfs.TempDir(t)}
	b.env = append(login(b.home), "LANG=C", raceExit)
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(b.root(), "bin", "build")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(program, b.program()); err != nil {
		copied, err := os.ReadFile(program)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(b.program(), copied, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func (b *builder) root() string { return filepath.Join(b.home, remote.Home) }

func (b *builder) program() string { return filepath.Join(b.root(), "bin", "build", programName) }

// pipe is a connection to devtools on a builder.
type pipe struct {
	io.Reader
	io.WriteCloser
	command *exec.Cmd
}

func (p *pipe) Close() {
	_ = p.WriteCloser.Close()
	_ = p.command.Wait()
}

func (b *builder) connect(ctx context.Context) (Connection, error) {
	if _, err := os.Lstat(b.home + "-offline"); err == nil {
		return nil, &remote.UnreachableError{Reason: "it is off"}
	}
	if b.client != nil {
		return b.client.Connect(ctx)
	}
	command := session(b.program(), "__remote", "serve", sender)
	command.Env, command.Dir, command.Stderr = b.env, b.home, os.Stderr
	in, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := command.Start(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.sessions = append(b.sessions, command.Process)
	b.mu.Unlock()
	// The first line tells about the system.
	for next := []byte{0}; next[0] != '\n'; {
		if _, err := out.Read(next); err != nil {
			_ = command.Wait()
			return nil, &remote.UnreachableError{Reason: err.Error()}
		}
	}
	return &pipe{out, in, command}, nil
}

// spot is where a project is.
type spot struct{ Folder, Private, Kept string }

func (p Project) spot() spot { return spot{p.Folder, p.Private, p.Kept} }

func (s spot) project() Project {
	return Project{Folder: s.Folder, Private: s.Private, Kept: s.Kept, Host: "builder", Exclude: []string{"ignored/"}}
}

// plan is what the program in the terminal runs.
type plan struct {
	Local   bool
	Home    string
	Env     []string
	Client  *remote.Client
	Project spot
	// Attach continues with the earlier command.
	Attach bool
	// Arguments run in Directory.
	Arguments []string
	Directory string
	Values    []Value
}

// runPlan runs a plan as devtools does, here or on the builder.
func runPlan(text string) int {
	var p plan
	if err := json.Unmarshal([]byte(text), &p); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 99
	}
	if limit, err := time.ParseDuration(os.Getenv("TEST_STUCK")); err == nil {
		debug.SetTraceback("all")
		time.AfterFunc(limit, func() { panic("stuck") })
	}
	ctx, stop := signalContext()
	defer stop()
	if p.Local {
		code, failure := process.Execute(ctx, p.Arguments, filepath.Join(p.Project.Folder, p.Directory), os.Environ(), os.Stdin, os.Stdout, os.Stderr)
		if failure != nil {
			fmt.Fprintln(os.Stderr, failure.Message)
			return failure.ExitCode
		}
		return code
	}
	b := &builder{home: p.Home, env: p.Env, client: p.Client}
	there := p.Project.project()
	there.Connect = b.connect
	there.Notify = func(n Notice) {
		fmt.Fprintln(os.Stderr, map[Notice]string{ConnectionLost: "connection lost", Reconnected: "reconnected"}[n])
	}
	var run *Run
	if !p.Attach {
		var err error
		run, err = there.Prepare(ctx, Command{Name: "test", Arguments: p.Arguments, Directory: p.Directory, Environment: os.Environ(), Values: p.Values})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 98
		}
		defer run.Close()
	}
	connection, err := b.connect(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 97
	}
	var result Result
	if p.Attach {
		left, _ := there.Earlier(ctx)
		result, err = there.Attach(ctx, connection, left[0], Command{}, os.Stdin, os.Stdout, os.Stderr)
	} else {
		result, err = run.Execute(ctx, connection, os.Stdin, os.Stdout, os.Stderr)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 96
	}
	return result.Code
}

// program runs a plan in a process of its own.
func program(t *testing.T, p plan) *exec.Cmd {
	t.Helper()
	text, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exec.Command(executable, "__client", string(text))
}

// folder is a project here.
func folder(t testing.TB) Project {
	t.Helper()
	directory := testfs.TempDir(t)
	p := Project{Folder: filepath.Join(directory, "my project"), Private: filepath.Join(directory, "private"), Kept: filepath.Join(directory, "kept"), Host: "builder", Exclude: []string{"ignored/"}}
	if err := os.Mkdir(p.Folder, 0755); err != nil {
		t.Fatal(err)
	}
	return p
}

func repository(t testing.TB) Project {
	t.Helper()
	p := folder(t)
	if err := os.WriteFile(filepath.Join(p.Folder, "file"), []byte("one\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, arguments := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-qm", "one"}} {
		if output, err := exec.Command("git", append([]string{"-C", p.Folder}, arguments...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", arguments, err, output)
		}
	}
	return p
}

func execute(t testing.TB, b *builder, p Project, c Command, in io.Reader) (Result, string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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
	var out, diagnostic bytes.Buffer
	result, err := run.Execute(ctx, connection, in, &out, &diagnostic)
	return result, out.String(), diagnostic.String(), err
}
