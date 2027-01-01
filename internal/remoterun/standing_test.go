package remoterun

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/testfs"
	"github.com/jinyongp/devtools/internal/wire"
)

func TestStandings(t *testing.T) {
	for _, test := range []struct {
		name string
		t    traces
		want standing
	}{
		{"nothing is there", traces{}, absent},
		{"the login shell works", traces{exists: true}, preparing},
		{"its process checks the tools", traces{exists: true, held: true}, preparing},
		{"the connection broke before the start", traces{exists: true, prevented: true, held: true}, absent},
		{"it started", traces{exists: true, begun: true, held: true}, running},
		{"the host restarted meanwhile", traces{exists: true, begun: true}, unknown},
		{"it ended", traces{exists: true, begun: true, held: true, finished: true}, ended},
		{"the host restarted afterwards", traces{exists: true, begun: true, finished: true}, ended},
	} {
		if got := test.t.standing(); got != test.want {
			t.Errorf("%s: %s, want %s", test.name, got, test.want)
		}
	}
}

// TestConnectionAtTheEnd connects to a process that ends just now. It must not
// answer, because the other side would take that for a command without an end.
func TestConnectionAtTheEnd(t *testing.T) {
	h := &holder{finished: true}
	h.changed = sync.NewCond(&h.mu)
	here, there := net.Pipe()
	go h.answer(t.Context(), there)
	if err := writeOpening(here, opening{Kind: runStream}); err != nil {
		t.Fatal(err)
	}
	_ = here.SetReadDeadline(time.Now().Add(10 * time.Second))
	if n, err := here.Read(make([]byte, 100)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatal(n, err)
	}
}

// TestStartAfterTheAnswer has a connection that arrives after the one which
// replaced it. The other side knows by then that the command does not start.
func TestStartAfterTheAnswer(t *testing.T) {
	h := &holder{directory: filepath.Join(t.TempDir(), "run"), closed: map[uint8]func(){}}
	h.changed = sync.NewCond(&h.mu)
	for _, o := range []order{{Attach: &attach{}}, {Start: &start{}}} {
		here, there := net.Pipe()
		go h.answer(t.Context(), there)
		messages := wire.New(here)
		if err := errors.Join(writeOpening(here, opening{Kind: runStream}), messages.Send(o), messages.Flush()); err != nil {
			t.Fatal(err)
		}
		for answer := (report{}); answer.Gone == nil; {
			if err := messages.Receive(&answer); err != nil {
				t.Fatal(err)
			}
		}
		if o.Start != nil {
			_ = here.Close()
		}
	}
	if h.wait() != nil {
		t.Error("it starts")
	}
}

// TestPreventedWhileItsProcessStarts asks for a command when its process does
// not listen yet. The other side takes the answer before that changes.
func TestPreventedWhileItsProcessStarts(t *testing.T) {
	h := &host{ctx: t.Context(), home: home(testfs.TempDir(t)), sender: sender}
	run := strings.Repeat("0", 32)
	if _, err := h.home.create(run); err != nil {
		t.Fatal(err)
	}
	connection, where, known, err := h.reach(t.Context(), run)
	if connection != nil || where != absent || err != nil {
		t.Fatal(connection, where, err)
	}
	here, there := net.Pipe()
	told := make(chan struct{})
	go func() {
		h.tell(run, there, where, known)
		close(told)
	}()
	messages, answer := wire.New(here), report{}
	err = errors.Join(messages.Send(order{Attach: &attach{}}), messages.Flush())
	for err == nil && answer.Gone == nil {
		err = messages.Receive(&answer)
	}
	if err = errors.Join(err, messages.Send(order{Received: true}), messages.Flush(), here.Close()); err != nil || answer.Gone.Started {
		t.Fatalf("%+v %v", answer, err)
	}
	<-told
	late := &holder{home: h.home, program: filepath.Join(t.TempDir(), programName), directory: h.home.run(run), folder: Folder{ID: "folder", Name: "project"}}
	late.changed = sync.NewCond(&late.mu)
	release, err := use(t.Context(), h.home.used("folder"))
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := os.MkdirAll(foldersync.Remote{Directory: h.home.work("folder"), Name: "project"}.Folder(), 0700); err != nil {
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	late.execute(t.Context(), start{Arguments: []string{program, "-test.run=^$"}})
	// Another look finds the process, which gives the same answer.
	if late.started != nil || late.gone == nil {
		t.Errorf("%+v %+v %+v", late.started, late.gone, late.refused)
	}
}

// TestForgottenWhileConnected has the result at the other side, which lost an
// earlier connection without a sign of it.
func TestForgottenWhileConnected(t *testing.T) {
	h := &holder{directory: filepath.Join(t.TempDir(), "run"), ended: &outcome{}, client: &client{}}
	h.changed = sync.NewCond(&h.mu)
	here, there := net.Pipe()
	go func() { _ = writeOpening(here, opening{Kind: forgetStream}) }()
	if h.answer(t.Context(), there); !h.finished {
		t.Error("the process stays")
	}
}

// TestOutputAfterTheEnd gives a busy computer time to read what the command
// wrote last, when the streams stay open.
func TestOutputAfterTheEnd(t *testing.T) {
	p := &pump{done: make(chan struct{})}
	p.waiting.Store(time.Now().Add(-time.Second).UnixNano())
	over := time.Now()
	read := atomic.Bool{}
	time.AfterFunc(quiet/2, func() {
		read.Store(true)
		close(p.done)
	})
	if (&holder{}).finish(p, over); !read.Load() {
		t.Error("the last output is not here")
	}
}
