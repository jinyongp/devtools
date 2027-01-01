//go:build !windows

package remoterun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/mux"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/wire"
)

// fragile is a connection that the test can break. The host does not notice it
// when it breaks in silence.
type fragile struct {
	Connection
	in     *io.PipeReader
	break1 func()
	broken chan struct{}
	silent bool
	// limited is set when it breaks after some more bytes, which left counts.
	// Nothing more arrives while before runs.
	limited atomic.Bool
	left    atomic.Int64
	before  func()
}

func weak(t testing.TB, connection Connection, silent bool) *fragile {
	in, arrived := io.Pipe()
	w := &fragile{Connection: connection, in: in, broken: make(chan struct{}), silent: silent}
	w.break1 = sync.OnceFunc(func() {
		close(w.broken)
		_ = arrived.CloseWithError(io.ErrUnexpectedEOF)
		if p, here := connection.(*pipe); here && !silent {
			_ = p.command.Process.Kill()
		}
	})
	go func() {
		_, err := io.Copy(writer(func(b []byte) error {
			if w.limited.Load() {
				if w.left.Add(-int64(len(b))) < 0 {
					if w.before != nil {
						w.before()
					}
					w.break1()
				}
			}
			_, err := arrived.Write(b)
			return err
		}), connection)
		_ = arrived.CloseWithError(errors.Join(err, io.EOF))
	}()
	t.Cleanup(connection.Close)
	return w
}

func (w *fragile) Read(b []byte) (int, error) { return w.in.Read(b) }

func (w *fragile) Write(b []byte) (int, error) {
	select {
	case <-w.broken:
		return 0, io.ErrClosedPipe
	default:
		return w.Connection.Write(b)
	}
}

func (w *fragile) Close() {
	select {
	case <-w.broken:
		if w.silent {
			return
		}
	default:
	}
	w.Connection.Close()
}

// offline puts the host out of reach.
func (b *builder) offline(off bool) {
	b.t.Helper()
	path := b.home + "-offline"
	if off {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			b.t.Fatal(err)
		}
		b.t.Cleanup(func() { _ = os.Remove(path) })
	} else {
		_ = os.Remove(path)
	}
}

// counted is a command that notes each of its runs.
func counted(b *builder, id int, more string) (Command, func() int) {
	file := filepath.Join(b.home, fmt.Sprint("count-", id))
	return script(fmt.Sprintf("echo run >> %q; %s", file, more)), func() int {
		text, _ := os.ReadFile(file)
		return strings.Count(string(text), "run")
	}
}

// settled runs a last command, which also tells the host what arrived, and then
// looks for what is left.
func (b *builder) settled(p Project) {
	b.t.Helper()
	p.Connect = nil
	if result, output, _, err := execute(b.t, b, p, script("echo last"), nil); err != nil || result.Code != 0 || output != "last\n" {
		b.t.Fatal(result, output, err)
	}
	b.forgotten()
	if left, attended := p.Earlier(b.t.Context()); len(left)+len(attended) != 0 {
		b.t.Fatal(left, attended)
	}
}

// TestBrokenAtAnyTime breaks the connection at many moments from the first byte
// to the end. The command has to run once or not at all, and the user gets all
// of its output, its exit code and its files.
func TestBrokenAtAnyTime(t *testing.T) {
	before := silence
	silence = 150 * time.Millisecond
	t.Cleanup(func() { silence = before })
	want := strings.Builder{}
	for i := range 30 {
		fmt.Fprintln(&want, "line", i)
	}
	for _, test := range []struct {
		name   string
		silent bool
		// count is how often it breaks, each time later. The steps grow, as
		// much happens soon after the connection.
		count int
	}{
		{"no network", false, 60},
		{"silence", true, 30},
		{"SSH", false, 30},
	} {
		silent := test.silent
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			b, p := (*builder)(nil), repository(t)
			if test.name == "SSH" {
				b = overSSH(t)
			} else {
				b = newBuilder(t)
				b.env = append(b.env, "TEST_SILENCE=150ms")
			}
			seen := map[string]int{}
			silenced := []*fragile{}
			// The first run sends the folder. The next one is not broken either, and
			// tells how long the others take on this computer.
			whole := time.Duration(0)
			for i := range test.count + 2 {
				cut := whole * time.Duration((i-2)*(i-2)) / time.Duration(test.count*test.count)
				cuts := []time.Duration{cut, whole * time.Duration(i%7) / 28}
				// Some do not depend on the time: they break with the first output, and
				// the command waits until that is noticed.
				held, goOn, cutNow := i >= 2 && i%5 == 0, "", func() {}
				if i < 2 || held {
					cuts = nil
				}
				if held {
					goOn = filepath.Join(b.home, fmt.Sprint("go-on-", i))
				}
				timers, breaking := []*time.Timer{}, sync.WaitGroup{}
				// One that is under way must not end a connection of the next run.
				calm := func() {
					for _, timer := range timers {
						if timer.Stop() {
							breaking.Done()
						}
					}
					breaking.Wait()
				}
				connect := func(ctx context.Context) (Connection, error) {
					if b.server != nil && len(cuts) != 0 {
						// That can be before the login, too.
						breaking.Add(1)
						timers = append(timers, time.AfterFunc(cuts[0], func() { b.server.Break(); breaking.Done() }))
						cuts = cuts[1:]
						return b.connect(ctx)
					}
					connection, err := b.connect(ctx)
					if b.server != nil {
						cutNow = b.server.Break
					}
					if err != nil || b.server != nil || !held && len(cuts) == 0 {
						return connection, err
					}
					w := weak(t, connection, silent)
					silenced = append(silenced, w)
					if cutNow = w.break1; held {
						return w, nil
					}
					time.AfterFunc(cuts[0], w.break1)
					cuts = cuts[1:]
					return w, nil
				}
				notices := []Notice{}
				p.Connect, p.Patience, p.Notify = connect, 20*time.Second, func(n Notice) {
					if notices = append(notices, n); held {
						_ = os.WriteFile(goOn, nil, 0600)
					}
				}
				c, runs := counted(b, i, fmt.Sprintf("i=0; while [ $i -lt 30 ]; do echo line $i; i=$((i+1)); sleep 0.003; done; while [ -n %q ] && [ ! -e %q ]; do sleep 0.01; done; echo %d > made; exit 5", goOn, goOn, i))
				run, err := p.Prepare(t.Context(), c)
				if err != nil {
					t.Fatal(err)
				}
				began := time.Now()
				connection, err := connect(t.Context())
				if unreachable := (*remote.UnreachableError)(nil); errors.As(err, &unreachable) {
					run.Close()
					calm()
					seen["not connected"]++
					continue
				} else if err != nil {
					t.Fatal(err)
				}
				out, first := bytes.Buffer{}, sync.Once{}
				result, err := run.Execute(t.Context(), connection, nil, writer(func(text []byte) error {
					if held {
						first.Do(func() { cutNow() })
					}
					_, err := out.Write(text)
					return err
				}), io.Discard)
				run.Close()
				calm()
				if held && (!result.Started || len(notices) != 2) {
					t.Fatalf("cut with the first output: %+v %v %v", result, err, notices)
				}
				if i < 2 {
					whole = time.Since(began)
				}
				made, _ := os.ReadFile(filepath.Join(p.Folder, "made"))
				if result.Started {
					if err != nil || result.Code != 5 || out.String() != want.String() || result.Lost != 0 || string(made) != fmt.Sprintln(i) || runs() != 1 {
						t.Fatalf("cut after %v: %+v %v, ran %d times, made %q\n%s", cut, result, err, runs(), made, out.String())
					}
				} else if err == nil || runs() != 0 || out.Len() != 0 {
					t.Fatalf("cut after %v: %v, ran %d times\n%s", cut, err, runs(), out.String())
				}
				if left, attended := p.Earlier(t.Context()); len(left)+len(attended) != 0 {
					t.Fatal(left, attended)
				}
				seen[fmt.Sprint("started ", result.Started, ", reconnected ", len(notices) > 0)]++
				if silent {
					// The host still holds the folder for the silent connection.
					time.Sleep(silence + 50*time.Millisecond)
				}
			}
			if t.Log(seen); b.server == nil && seen["started false, reconnected false"] == 0 {
				t.Error("the connection did not break at all of these moments")
			}
			for _, w := range silenced {
				w.Connection.Close()
			}
			b.age()
			b.settled(p)
		})
	}
}

// TestBrokenWithoutTheAnswer breaks the connection when the host had the time to
// start the command, but its answers did not arrive from some place on.
func TestBrokenWithoutTheAnswer(t *testing.T) {
	b := newBuilder(t)
	try := func(t *testing.T, id int, after int64) (int64, bool) {
		p := repository(t)
		// It still runs when that is known here.
		goOn := filepath.Join(b.home, fmt.Sprint("known-", id))
		c, runs := counted(b, id, fmt.Sprintf("echo up; until [ -e %q ]; do sleep 0.01; done; sleep 0.1; echo there > made; exit 5", goOn))
		var w *fragile
		// arrived is how much did until the first output.
		arrived, early := atomic.Int64{}, atomic.Bool{}
		out, notices := bytes.Buffer{}, []Notice{}
		p.Connect = func(ctx context.Context) (Connection, error) {
			connection, err := b.connect(ctx)
			if err != nil || w != nil {
				return connection, err
			}
			w = weak(t, connection, false)
			w.left.Store(after)
			w.before = func() {
				for i := 0; i < 50 && runs() == 0; i++ {
					time.Sleep(10 * time.Millisecond)
				}
				early.Store(runs() != 0 && arrived.Load() == 0)
			}
			w.limited.Store(true)
			return w, nil
		}
		p.Notify = func(n Notice) { notices = append(notices, n) }
		run, err := p.Prepare(t.Context(), c)
		if err != nil {
			t.Fatal(err)
		}
		defer run.Close()
		connection, err := p.Connect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		result, err := run.Execute(t.Context(), connection, nil, writer(func(text []byte) error {
			arrived.CompareAndSwap(0, after-w.left.Load())
			_, _ = out.Write(text)
			return os.WriteFile(goOn, nil, 0600)
		}), io.Discard)
		made, _ := os.ReadFile(filepath.Join(p.Folder, "made"))
		if result.Started {
			if err != nil || result.Code != 5 || out.String() != "up\n" || string(made) != "there\n" || runs() != 1 {
				t.Errorf("without the answer after %d: %+v %v, ran %d times, made %q, %v\n%s", after, result, err, runs(), made, notices, out.String())
			}
		} else if err == nil || runs() != 0 || out.Len() != 0 || early.Load() {
			t.Errorf("without the answer after %d: %v, ran %d times\n%s", after, err, runs(), out.String())
		}
		return arrived.Load(), early.Load()
	}
	all, _ := try(t, 0, math.MaxInt64)
	early := atomic.Int32{}
	const count = 40
	t.Run("after", func(t *testing.T) {
		for i := range count {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				if _, before := try(t, i+1, all*int64(i)/count); before {
					early.Add(1)
				}
			})
		}
	})
	if t.Logf("%d bytes, %d of %d started before that was known", all, early.Load(), count); early.Load() == 0 {
		t.Error("the command never started before the answer")
	}
	b.restart()
}

// TestBrokenWhileReceiving breaks the connection at many places while the result
// arrives. What changed on both sides is kept once, and told once.
func TestBrokenWhileReceiving(t *testing.T) {
	b := newBuilder(t)
	try := func(t *testing.T, after int64) (string, bool) {
		p := repository(t)
		notices := 0
		p.Notify = func(Notice) { notices++ }
		var w *fragile
		p.Connect = func(ctx context.Context) (Connection, error) {
			connection, err := b.connect(ctx)
			if err != nil || w != nil {
				return connection, err
			}
			w = weak(t, connection, false)
			return w, nil
		}
		flag := filepath.Join(b.home, fmt.Sprint("go-", after))
		c := script(fmt.Sprintf("echo up; until [ -e %q ]; do sleep 0.01; done; echo there > file; mkdir out; echo made > out/made; echo new > new; git add file; git -c user.name=b -c user.email=b@example.com commit -qm there; git tag built", flag))
		c.Outputs = []string{"out"}
		run, err := p.Prepare(t.Context(), c)
		if err != nil {
			t.Fatal(err)
		}
		defer run.Close()
		connection, err := p.Connect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		result, err := run.Execute(t.Context(), connection, nil, writer(func([]byte) error {
			w.left.Store(after)
			w.limited.Store(true)
			return errors.Join(os.WriteFile(filepath.Join(p.Folder, "file"), []byte("here\n"), 0644),
				exec.Command("git", "-C", p.Folder, "-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-qam", "here").Run(), os.WriteFile(flag, nil, 0600))
		}), io.Discard)
		if err != nil || !result.Started || result.Code != 0 {
			t.Fatalf("broken after %d: %+v %v", after, result, err)
		}
		r := result.Received
		text := fmt.Sprint(r.Files.Received, r.Files.Outputs, r.Files.Left, r.Git.Updated, r.Git.HeadKept, r.Git.IndexKept)
		for _, k := range r.Files.Kept {
			saved, err := os.ReadFile(k.Saved)
			text += fmt.Sprint(" kept ", k.Path, " ", string(saved), err)
		}
		for _, s := range r.Git.Saved {
			text += fmt.Sprint(" saved ", s.Reference.Name, " as ", s.As)
		}
		for _, name := range []string{"file", "new", "out/made"} {
			body, err := os.ReadFile(filepath.Join(p.Folder, name))
			text += fmt.Sprint(" ", name, " ", string(body), err)
		}
		return strings.ReplaceAll(text, p.Folder, "FOLDER"), notices > 0
	}
	want, _ := try(t, math.MaxInt64)
	t.Log(want)
	breaks := atomic.Int32{}
	t.Run("after", func(t *testing.T) {
		for i := range 80 {
			after := int64(1000 + i*20)
			t.Run(fmt.Sprint(after), func(t *testing.T) {
				t.Parallel()
				got, broken := try(t, after)
				if got != want {
					t.Errorf("%s\nwant\n%s", got, want)
				}
				if broken {
					breaks.Add(1)
				}
			})
		}
	})
	if t.Logf("%d of 80 broke", breaks.Load()); breaks.Load() == 0 {
		t.Error("the connection did not break while the result arrived")
	}
	// Some hosts were not told that everything arrived.
	b.restart()
}

// age makes the commands that never started old enough to be removed with the
// next connection. Their process there was killed before it could do that.
func (b *builder) age() {
	b.t.Helper()
	list, _ := filepath.Glob(filepath.Join(b.root(), "runs", "*"))
	for _, directory := range list {
		if _, err := os.Lstat(filepath.Join(directory, begunName)); err == nil {
			continue
		}
		b.t.Log("never started:", filepath.Base(directory))
		before := time.Now().Add(-25 * time.Hour)
		_ = os.Chtimes(directory, before, before)
	}
}

// TestStoppedWhileDisconnected presses Ctrl-C while the host is out of reach,
// and continues later in another process.
func TestStoppedWhileDisconnected(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	w := plan{Project: p.spot(), Arguments: []string{"sh", "-c", `echo ready; read a; echo "got $a"; while [ ! -e go ]; do sleep 0.02; done; echo on; touch made; exit 7`}, Home: b.home, Env: b.env}
	s := open(t, w, streams{})
	s.until("ready")
	b.offline(true)
	b.cut()
	s.until("connection lost")
	// What is typed meanwhile is for the command, and Ctrl-C for devtools.
	s.types("typed\n")
	b.offline(false)
	s.until("reconnected")
	s.until("got typed")
	b.offline(true)
	b.cut()
	s.until("connection lost")
	s.types("\x03")
	if text, code := s.end(); code != 96 || !strings.Contains(text, ErrDetached.Error()) {
		t.Fatalf("exit code %d\n%s", code, text)
	}
	b.offline(false)
	left, _ := p.Earlier(t.Context())
	if len(left) != 1 || left[0].Name != "test" || left[0].Program != "sh" {
		t.Fatal(left)
	}
	// The command goes on.
	if c := b.collect(p, left[0]); !c.Exists || !c.Running || c.Unknown {
		t.Fatalf("%+v", c)
	}
	s = open(t, plan{Project: p.spot(), Attach: true, Home: b.home, Env: b.env}, streams{})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		left, attended := p.Earlier(t.Context())
		if len(left) == 0 && len(attended) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(left, attended)
		}
	}
	if err := os.WriteFile(b.file("go"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	// Only the output that was not shown before comes.
	if text, code := s.end(); code != 7 || text != "on\r\n" {
		t.Fatalf("exit code %d\n%q", code, text)
	}
	if _, err := os.Stat(filepath.Join(p.Folder, "made")); err != nil {
		t.Fatal(err)
	}
	b.settled(p)
}

// cut ends the connections of a host, and nothing else there.
func (b *builder) cut() {
	b.t.Helper()
	if err := exec.Command("pkill", "-KILL", "-f", b.root()+".*__remote serve").Run(); err != nil {
		b.t.Fatal(err)
	}
}

// restart ends everything that runs on a host, as a power failure does.
func (b *builder) restart() {
	b.t.Helper()
	for len(b.processes()) > 0 {
		_ = exec.Command("pkill", "-KILL", "-f", b.root()).Run()
		time.Sleep(5 * time.Millisecond)
	}
}

// file is a path in the only copy of a folder there.
func (b *builder) file(name string) string {
	b.t.Helper()
	found, _ := filepath.Glob(filepath.Join(b.root(), "work/*/files/*"))
	if len(found) != 1 {
		b.t.Fatal(found)
	}
	return filepath.Join(found[0], name)
}

func (b *builder) collect(p Project, e Earlier) Collected {
	b.t.Helper()
	connection, err := b.connect(b.t.Context())
	if err != nil {
		b.t.Fatal(err)
	}
	c, err := p.Collect(b.t.Context(), connection, e)
	if err != nil {
		b.t.Fatal(err)
	}
	return c
}

// TestKilledAtAnyTime ends the process here without a chance to react. The
// command runs once or not at all, and the next process gets its result.
func TestKilledAtAnyTime(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	seen := map[string]int{}
	for i := range 40 {
		c, runs := counted(b, i, fmt.Sprintf("sleep 0.1; echo %d > made; exit %d", i, i%3))
		local := program(t, plan{Project: p.spot(), Arguments: c.Arguments, Home: b.home, Env: b.env})
		if err := local.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(i) * 8 * time.Millisecond)
		_, _ = local.Process.Kill(), local.Wait()
		left, attended := p.Earlier(t.Context())
		if len(left) > 1 || len(attended) != 0 {
			t.Fatal(left, attended)
		}
		what := "nothing is left"
		for _, e := range left {
			got := b.collect(p, e)
			for got.Running {
				time.Sleep(5 * time.Millisecond)
				got = b.collect(p, e)
			}
			if what = fmt.Sprint("exists ", got.Exists); got.Exists && (got.Unknown || got.Code != i%3) || got.Exists != (runs() == 1) {
				t.Fatalf("killed after %d ms: %+v, ran %d times", 8*i, got, runs())
			}
			// It arrives once.
			if got := b.collect(p, e); got.Exists {
				t.Fatalf("%+v", got)
			}
		}
		if made, _ := os.ReadFile(filepath.Join(p.Folder, "made")); (string(made) == fmt.Sprintln(i)) != (runs() == 1) || runs() > 1 {
			t.Fatalf("killed after %d ms: ran %d times, made %q", 8*i, runs(), made)
		}
		seen[what]++
	}
	t.Log(seen)
	b.settled(p)
}

// detached starts a command and leaves it when it wrote its first line.
func (b *builder) detached(p Project, c Command) Earlier {
	b.t.Helper()
	p.Connect, p.Patience = func(context.Context) (Connection, error) { return nil, errors.New("no more connections") }, time.Second
	run, err := p.Prepare(b.t.Context(), c)
	if err != nil {
		b.t.Fatal(err)
	}
	defer run.Close()
	connection, err := b.connect(b.t.Context())
	if err != nil {
		b.t.Fatal(err)
	}
	w := weak(b.t, connection, false)
	result, err := run.Execute(b.t.Context(), w, nil, writer(func([]byte) error { w.break1(); return nil }), io.Discard)
	var lost *LostError
	if !errors.As(err, &lost) || !result.Started {
		b.t.Fatalf("%+v %v", result, err)
	}
	left, _ := p.Earlier(b.t.Context())
	for _, e := range left {
		if e.ID == result.ID {
			return e
		}
	}
	b.t.Fatal(left)
	return Earlier{}
}

func (b *builder) attach(p Project, e Earlier) (Result, string, error) {
	b.t.Helper()
	connection, err := b.connect(b.t.Context())
	if err != nil {
		b.t.Fatal(err)
	}
	out := bytes.Buffer{}
	result, err := p.Attach(b.t.Context(), connection, e, Command{}, strings.NewReader(""), &out, io.Discard)
	return result, out.String(), err
}

// ended waits until a command there is over.
func (b *builder) ended(e Earlier) {
	b.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if known, err := readRecord(home(b.root()).run(e.ID)); err == nil && known.Ended {
			return
		}
		if time.Now().After(deadline) {
			b.t.Fatal("the command did not end")
		}
	}
}

// TestRestartedHost ends all processes there, before and after the command ended.
func TestRestartedHost(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	e := b.detached(p, script("touch made; echo one; sleep 30"))
	b.restart()
	result, output, err := b.attach(p, e)
	if !errors.Is(err, ErrUnknown) || !result.Started || output != "" || result.Received.Files.Received != 1 {
		t.Fatalf("%+v %q %v", result, output, err)
	}
	e = b.detached(p, script("touch again; echo one; sleep 0.1; echo two; exit 3"))
	b.ended(e)
	b.restart()
	result, output, err = b.attach(p, e)
	if err != nil || !result.Started || result.Code != 3 || output != "" || result.Lost != 4 || result.Received.Files.Received != 1 {
		t.Fatalf("%+v %q %v", result, output, err)
	}
	// The same without anybody who asks for the output.
	e = b.detached(p, script("touch third; echo one; sleep 30"))
	b.restart()
	if c := b.collect(p, e); !c.Exists || !c.Unknown || c.Running || c.Received.Files.Received != 1 {
		t.Fatalf("%+v", c)
	}
	b.settled(p)
	// While it is connected, too.
	p.Connect = b.connect
	out := writer(func([]byte) error { b.restart(); return nil })
	run, err := p.Prepare(t.Context(), script("touch fourth; echo one; sleep 30"))
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	connection, err := b.connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	result, err = run.Execute(t.Context(), connection, nil, out, io.Discard)
	if !errors.Is(err, ErrUnknown) || !result.Started || result.Received.Files.Received != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	b.settled(p)
	// Only the process that held the command, while the connection stays.
	result, _, _, err = execute(t, b, p, script(`touch fifth; kill -KILL $PPID; sleep 30`), nil)
	if !errors.Is(err, ErrUnknown) || !result.Started || result.Received.Files.Received != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	b.settled(p)
}

// TestOutputWhileDisconnected writes more than the host keeps.
func TestOutputWhileDisconnected(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	e := b.detached(p, script("echo first; i=0; while [ $i -lt 300 ]; do head -c 40000 /dev/zero | tr '\\0' a; i=$((i+1)); done; echo last"))
	b.ended(e)
	// Some of it can arrive together with the first line.
	shown, err := os.ReadFile(filepath.Join(p.waiting(), e.ID, seenName))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := strconv.ParseInt(string(shown), 10, 64)
	result, output, err := b.attach(p, e)
	total := int64(len("first\n")+300*40000+len("last\n")) - before
	if err != nil || result.Code != 0 || !strings.HasSuffix(output, "a\nlast\n") && !strings.HasSuffix(output, "alast\n") || result.Lost+int64(len(output)) != total || len(output) < unseenLimit-pieceSize || len(output) > unseenLimit {
		t.Fatalf("%d bytes, %d lost of %d: %+v %v", len(output), result.Lost, total, result, err)
	}
	b.settled(p)
}

// TestStop ends commands from another process.
func TestStop(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	stop := func(id string) bool {
		t.Helper()
		connection, err := b.connect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		was, err := p.Stop(t.Context(), connection, id)
		if err != nil {
			t.Fatal(err)
		}
		return was
	}
	gone := func(e Earlier) {
		t.Helper()
		b.forgotten()
		if left, attended := p.Earlier(t.Context()); len(left)+len(attended) != 0 {
			t.Fatal(left, attended)
		}
		if got := b.collect(p, e); got.Exists {
			t.Fatalf("%+v", got)
		}
	}
	e := b.detached(p, script("echo one; sleep 30"))
	other := &host{ctx: t.Context(), home: home(b.root()), sender: "fedcba9876543210"}
	if _, err := other.stop(e.ID); err == nil || !strings.Contains(err.Error(), "another computer") {
		t.Errorf("another computer stopped it: %v", err)
	}
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	streams := mux.New(far)
	go func() {
		if stream, err := streams.Accept(); err == nil {
			other.serveAgain(t.Context(), opening{Run: e.ID, Folder: p.copied()}, stream)
		}
	}()
	stream, err := mux.New(near).Open()
	if err != nil {
		t.Fatal(err)
	}
	began, answer := time.Now(), report{}
	messages := wire.New(stream)
	if err := errors.Join(messages.Send(order{}), messages.Flush(), messages.Receive(&answer)); err != nil || answer.Refused == nil || !strings.Contains(answer.Refused.Failure.Message, "another computer") || time.Since(began) > reachWait/2 {
		t.Errorf("another computer got %+v after %v: %v", answer, time.Since(began), err)
	}
	if !stop(e.ID) {
		t.Error("it did not run")
	}
	gone(e)
	e = b.detached(p, script("echo one"))
	b.ended(e)
	if stop(e.ID) {
		t.Error("it ran")
	}
	gone(e)
	e = b.detached(p, script("echo one; sleep 30"))
	b.restart()
	if stop(e.ID) {
		t.Error("it ran")
	}
	gone(e)
	if stop(strings.Repeat("0", 32)) {
		t.Error("something ran")
	}
	// Somebody who waits for it sees how it ended.
	started := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		result, _, _, err := execute(t, b, p, script("echo $PPID; sleep 30"), nil)
		if err == nil && result.Code != 143 {
			err = fmt.Errorf("exit code %d", result.Code)
		}
		done <- err
	}()
	go func() {
		for {
			if _, attended := p.Earlier(context.Background()); len(attended) == 1 {
				if _, err := os.Stat(filepath.Join(home(b.root()).run(attended[0].ID), begunName)); err == nil {
					started <- attended[0].ID
					return
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	if !stop(<-started) {
		t.Error("it did not run")
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
	b.settled(p)
}

// TestPatience does not wait for ever without a user.
func TestPatience(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	p.Connect, p.Patience = b.connect, 300*time.Millisecond
	run, err := p.Prepare(t.Context(), script("echo one; sleep 1; exit 2"))
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	connection, err := b.connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	began := time.Time{}
	out := writer(func([]byte) error { began = time.Now(); b.offline(true); b.cut(); return nil })
	result, err := run.Execute(t.Context(), connection, nil, out, io.Discard)
	var lost *LostError
	if took := time.Since(began); !errors.As(err, &lost) || !result.Started || result.Ended || took < 300*time.Millisecond || took > 3*time.Second {
		t.Fatalf("%+v %v after %v", result, err, took)
	}
	b.offline(false)
	left, _ := p.Earlier(t.Context())
	if len(left) != 1 || left[0].ID != result.ID {
		t.Fatal(left)
	}
	if result, output, err := b.attach(p, left[0]); err != nil || result.Code != 2 || output != "" {
		t.Fatalf("%+v %q %v", result, output, err)
	}
	b.settled(p)
}

// TestStoppedAfterTheEnd presses Ctrl-C while the files come back.
func TestStoppedAfterTheEnd(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	for i := range 20 {
		ctx, cancel := context.WithCancelCause(t.Context())
		run, err := p.Prepare(ctx, script(fmt.Sprintf("echo %d > made; echo one", i)))
		if err != nil {
			t.Fatal(err)
		}
		connection, err := b.connect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := writer(func([]byte) error {
			time.AfterFunc(time.Duration(i)*3*time.Millisecond, func() { cancel(process.SignalError{Signal: syscall.SIGINT}) })
			return nil
		})
		// The command ignores it, because it ended already.
		result, err := run.Execute(ctx, connection, nil, out, io.Discard)
		run.Close()
		if err != nil || !result.Started {
			t.Fatalf("%+v %v", result, err)
		}
		if text, err := os.ReadFile(filepath.Join(p.Folder, "made")); err != nil || string(text) != fmt.Sprintln(i) {
			t.Fatal(string(text), err)
		}
	}
	b.settled(p)
}

// TestStoppedWhileReceiving presses Ctrl-C while the files of a command that
// ended arrive. Its result stays there for later.
func TestStoppedWhileReceiving(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT)
	defer signal.Stop(signals)
	run, err := p.Prepare(t.Context(), script("echo there > made; echo one; exit 3"))
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	connection, err := b.connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Another command here exchanges files just now.
	release := func() {}
	out := writer(func([]byte) (err error) {
		release, err = maintenance.LockExclusive(t.Context(), filepath.Join(p.Private, "lock"))
		time.AfterFunc(500*time.Millisecond, func() { _ = syscall.Kill(os.Getpid(), syscall.SIGINT) })
		return err
	})
	result, err := run.Execute(t.Context(), connection, nil, out, io.Discard)
	release()
	if !errors.Is(err, ErrDetached) || !result.Ended || result.Code != 3 {
		t.Fatalf("%+v %v", result, err)
	}
	if _, err := os.Lstat(filepath.Join(p.Folder, "made")); err == nil {
		t.Fatal("the file is here")
	}
	left, _ := p.Earlier(t.Context())
	if len(left) != 1 {
		t.Fatal(left)
	}
	if c := b.collect(p, left[0]); !c.Exists || c.Code != 3 || c.Received.Files.Received != 1 {
		t.Fatalf("%+v", c)
	}
	b.settled(p)
}
