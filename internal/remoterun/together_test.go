//go:build !windows

package remoterun

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/process"
)

// runner runs commands of a folder here or on a host.
type runner struct {
	t testing.TB
	p Project
	// b is nil for commands that run here.
	b *builder
}

// run returns what the user sees.
func (r runner) run(ctx context.Context, text string, out io.Writer) (int, error) {
	if r.b == nil {
		code, failure := process.Execute(ctx, []string{"sh", "-c", text}, r.p.Folder, os.Environ(), nil, out, out)
		if failure != nil {
			return failure.ExitCode, nil
		}
		return code, nil
	}
	run, err := r.p.Prepare(ctx, script(text))
	if err != nil {
		return 0, err
	}
	defer run.Close()
	connection, err := r.p.Connect(ctx)
	if err != nil {
		return 0, err
	}
	result, err := run.Execute(ctx, connection, nil, out, out)
	return result.Code, err
}

func (r runner) git(arguments ...string) string {
	r.t.Helper()
	output, err := exec.Command("git", append([]string{"-C", r.p.Folder, "-c", "user.name=a", "-c", "user.email=a@example.com"}, arguments...)...).CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v %s", arguments, err, output)
	}
	return string(output)
}

// state is what a folder has, with the lines of each file in order.
func (r runner) state() string {
	r.t.Helper()
	list := []string{}
	entries, err := os.ReadDir(r.p.Folder)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		text, err := os.ReadFile(filepath.Join(r.p.Folder, entry.Name()))
		if err != nil {
			r.t.Fatal(err)
		}
		lines := strings.Split(string(text), "\n")
		slices.Sort(lines)
		list = append(list, entry.Name()+": "+strings.Join(lines, " "))
	}
	return strings.Join(list, "\n") + "\n" + r.git("status", "--short") + r.git("log", "--format=%s", "--all")
}

func (r runner) write(name, text string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.p.Folder, name), []byte(text), 0644); err != nil {
		r.t.Fatal(err)
	}
}

// TestTogether runs several commands of one folder at the same time, here and on
// a host, and compares what they leave.
func TestTogether(t *testing.T) {
	commit := `git -c user.name=a -c user.email=a@example.com commit -q`
	for _, test := range []struct {
		name string
		do   func(r runner, start func(text string) *job)
	}{
		{"different commands", func(r runner, start func(string) *job) {
			for _, c := range []*job{start("echo a; echo a > a; exit 3"), start("echo b; echo b > b"), start("echo c; rm file; sleep 0.1")} {
				c.wait()
			}
		}},
		{"the same command", func(r runner, start func(string) *job) {
			list := []*job{}
			for range 6 {
				list = append(list, start("echo run; echo line >> shared; sleep 0.05; echo end >> shared"))
			}
			for _, c := range list {
				c.wait()
			}
		}},
		{"a command without an end", func(r runner, start func(string) *job) {
			endless := start("echo up > up; echo up; trap 'echo down > down; exit 0' INT; while :; do sleep 0.02; done")
			endless.until("up")
			start("cat up; echo tested > tested").wait()
			start("cat tested").wait()
			endless.interrupt()
			endless.wait()
		}},
		{"a file that changes here meanwhile", func(r runner, start func(string) *job) {
			long := start("echo up; while [ ! -e go ]; do sleep 0.02; done; cat file; echo more >> other")
			long.until("up")
			r.write("file", "edited\n")
			start("cat file; touch go").wait()
			long.wait()
		}},
		{"commits on both sides meanwhile", func(r runner, start func(string) *job) {
			long := start("echo up; while [ ! -e go ]; do sleep 0.02; done; git add a; " + commit + " -m there; git log --format=%s")
			long.until("up")
			r.write("here", "here\n")
			r.git("add", "here")
			r.git("commit", "-qm", "here")
			start("git log --format=%s; echo a > a; touch go").wait()
			long.wait()
			start("git log --format=%s; git status --short").wait()
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			results := [2]string{}
			for i, b := range []*builder{nil, newBuilder(t)} {
				r := runner{t: t, p: repository(t), b: b}
				shown := strings.Builder{}
				if b != nil {
					r.p.Connect = b.connect
				}
				test.do(r, func(text string) *job { return r.start(text, &shown) })
				results[i] = shown.String() + r.state()
				if b != nil {
					b.settled(r.p)
				}
			}
			if results[0] != results[1] {
				t.Errorf("here\n%s\nthere\n%s", results[0], results[1])
			}
		})
	}
}

// job is a command that runs next to others.
type job struct {
	t      testing.TB
	shown  *strings.Builder
	cancel context.CancelCauseFunc
	done   chan struct{}
	code   int
	err    error

	mu  sync.Mutex
	out bytes.Buffer
}

func (c *job) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.Write(b)
}

func (r runner) start(text string, shown *strings.Builder) *job {
	ctx, cancel := context.WithCancelCause(context.Background())
	c := &job{t: r.t, shown: shown, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		c.code, c.err = r.run(ctx, text, c)
	}()
	return c
}

func (c *job) until(text string) {
	c.t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Millisecond) {
		c.mu.Lock()
		found := strings.Contains(c.out.String(), text)
		c.mu.Unlock()
		if found {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatal("no output")
		}
	}
}

func (c *job) interrupt() { c.cancel(process.SignalError{Signal: syscall.SIGINT}) }

func (c *job) wait() {
	c.t.Helper()
	select {
	case <-c.done:
	case <-time.After(time.Minute):
		c.t.Fatal("the command does not end")
	}
	if c.err != nil {
		c.t.Fatal(c.err)
	}
	fmt.Fprintf(c.shown, "%s(%d)\n", c.out.String(), c.code)
}

// TestTogetherWithBreaks runs several commands at once while connections break
// and processes here are killed.
func TestTogetherWithBreaks(t *testing.T) {
	b, p := newBuilder(t), repository(t)
	wait := sync.WaitGroup{}
	lines := 0
	mu := sync.Mutex{}
	for i := range 12 {
		c, runs := counted(b, i, fmt.Sprintf("echo %d >> shared; echo up; sleep 0.1; echo %d > made-%d; exit %d", i, i, i, i))
		wait.Go(func() {
			if i%4 == 3 {
				// A process that gets killed.
				local := program(t, plan{Project: p.spot(), Arguments: c.Arguments, Home: b.home, Env: b.env})
				if err := local.Start(); err != nil {
					t.Error(err)
					return
				}
				time.Sleep(time.Duration(i) * 30 * time.Millisecond)
				_, _ = local.Process.Kill(), local.Wait()
				return
			}
			here := p
			cuts := 0
			first := func() {}
			here.Connect = func(ctx context.Context) (Connection, error) {
				connection, err := b.connect(ctx)
				if err != nil || cuts == 2 {
					return connection, err
				}
				cuts++
				w := weak(t, connection, false)
				if first = w.break1; cuts == 2 || i%4 == 0 {
					// The first one can also break before the start.
					time.AfterFunc(time.Duration(50+i*25)*time.Millisecond, w.break1)
				}
				return w, nil
			}
			run, err := here.Prepare(t.Context(), c)
			if err != nil {
				t.Error(err)
				return
			}
			defer run.Close()
			connection, err := here.Connect(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			result, err := run.Execute(t.Context(), connection, nil, writer(func([]byte) error { first(); return nil }), io.Discard)
			if result.Started && (err != nil || result.Code != i || runs() != 1) || !result.Started && (err == nil || runs() != 0) {
				t.Errorf("command %d: %+v %v, ran %d times", i, result, err, runs())
			}
			if result.Started {
				mu.Lock()
				lines++
				mu.Unlock()
			}
		})
	}
	wait.Wait()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		left, attended := p.Earlier(t.Context())
		if len(left)+len(attended) == 0 {
			break
		}
		for _, e := range left {
			if got := b.collect(p, e); got.Exists && !got.Running {
				if got.Unknown || got.Code%4 != 3 {
					t.Errorf("%+v", got)
				}
				lines++
			}
		}
		if time.Now().After(deadline) {
			t.Fatal(left, attended)
		}
	}
	text, err := os.ReadFile(filepath.Join(p.Folder, "shared"))
	made, _ := filepath.Glob(filepath.Join(p.Folder, "made-*"))
	if err != nil || strings.Count(string(text), "\n") != lines || len(made) != lines {
		t.Fatalf("%d commands ran, shared has\n%s\nand there are %q", lines, text, made)
	}
	t.Logf("%d commands ran", lines)
	b.settled(p)
}
