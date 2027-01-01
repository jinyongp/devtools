//go:build !windows

package remoterun

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
)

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
