package remoterun

import (
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
