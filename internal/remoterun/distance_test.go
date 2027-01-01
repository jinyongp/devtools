//go:build !windows

package remoterun

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// distant is a connection whose other end is far away.
type distant struct {
	Connection
	roundTrip time.Duration
	in        *io.PipeReader
	out       chan parcel
	sent      chan struct{}
}

type parcel struct {
	due  time.Time
	data []byte
}

func far(connection Connection, roundTrip time.Duration) *distant {
	in, arrived := io.Pipe()
	d := &distant{Connection: connection, roundTrip: roundTrip, in: in, out: make(chan parcel, 4096), sent: make(chan struct{})}
	back := make(chan parcel, 4096)
	go func() {
		defer close(back)
		for {
			buffer := make([]byte, 64<<10)
			n, err := connection.Read(buffer)
			if n > 0 {
				back <- parcel{time.Now().Add(roundTrip / 2), buffer[:n]}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		for p := range back {
			time.Sleep(time.Until(p.due))
			_, _ = arrived.Write(p.data)
		}
		_ = arrived.Close()
	}()
	go func() {
		defer close(d.sent)
		for p := range d.out {
			time.Sleep(time.Until(p.due))
			_, _ = connection.Write(p.data)
		}
	}()
	return d
}

func (d *distant) Read(b []byte) (int, error) { return d.in.Read(b) }

func (d *distant) Write(b []byte) (int, error) {
	d.out <- parcel{time.Now().Add(d.roundTrip / 2), bytes.Clone(b)}
	return len(b), nil
}

// Close lets what is on its way arrive, without waiting for it.
func (d *distant) Close() {
	close(d.out)
	go func() {
		<-d.sent
		d.Connection.Close()
	}()
}

// first tells when the first output came.
type first struct{ at time.Time }

func (f *first) Write(b []byte) (int, error) {
	if f.at.IsZero() {
		f.at = time.Now()
	}
	return len(b), nil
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

// TestRoundTrips counts how often a message and its answer have to cross the
// distance before a command starts and after it ended.
func TestRoundTrips(t *testing.T) {
	b, p := newBuilder(t), repository(t)
	defer b.forgotten()
	measure := func(roundTrip time.Duration) (start, end time.Duration) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := os.WriteFile(filepath.Join(p.Folder, "file"), []byte(time.Now().String()), 0644); err != nil {
			t.Fatal(err)
		}
		c := Command{Name: "test", Arguments: []string{"sh", "-c", "echo started; echo changed > made"}}
		run, err := p.Prepare(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		defer run.Close()
		connection, err := b.connect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out, began := &first{}, time.Now()
		if result, err := run.Execute(ctx, far(connection, roundTrip), nil, out, io.Discard); err != nil || result.Code != 0 {
			t.Fatal(result, err)
		}
		return out.at.Sub(began), time.Since(out.at)
	}
	measure(0)
	const roundTrip = 400 * time.Millisecond
	// A busy computer adds time of its own, but not every time.
	for attempt := 1; ; attempt++ {
		nearStart, nearEnd := measure(0)
		farStart, farEnd := measure(roundTrip)
		start, end := float64(farStart-nearStart)/float64(roundTrip), float64(farEnd-nearEnd)/float64(roundTrip)
		t.Logf("round trips: %.1f before the start, %.1f after the end (%v and %v without a distance)", start, end, nearStart, nearEnd)
		if start < 2.5 && end < 2.5 {
			return
		}
		if attempt == 5 {
			t.Fatal("more than two round trips")
		}
	}
}
