package mux

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"testing"
	"time"
)

func pair(t *testing.T) (here, there *Connection, end net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _, _ = a.Close(), b.Close() })
	return New(a), New(b), a
}

func noise(seed uint64, size int) []byte {
	random, data := rand.NewChaCha8([32]byte{byte(seed)}), make([]byte, size)
	_, _ = random.Read(data)
	return data
}

func TestStreamsAreIndependent(t *testing.T) {
	here, there, _ := pair(t)
	// Nobody reads the first stream, and its writer waits.
	stuck, err := here.Open()
	if err != nil {
		t.Fatal(err)
	}
	waits := make(chan error, 1)
	go func() { _, err := stuck.Write(make([]byte, window+1)); waits <- err }()
	blocked, err := there.Accept()
	if err != nil {
		t.Fatal(err)
	}
	wait := sync.WaitGroup{}
	for i := range 8 {
		stream, err := here.Open()
		if err != nil {
			t.Fatal(err)
		}
		other, err := there.Accept()
		if err != nil {
			t.Fatal(err)
		}
		question, answer := noise(uint64(i), 3*window+i), noise(uint64(100+i), window/2+i)
		exchange := func(s *Stream, send, want []byte) {
			wait.Go(func() {
				written := make(chan error, 1)
				go func() { _, err := s.Write(send); written <- errors.Join(err, s.CloseWrite()) }()
				if got, err := io.ReadAll(s); err != nil || !bytes.Equal(got, want) {
					t.Errorf("stream %d: %d of %d bytes, %v", i, len(got), len(want), err)
				}
				if err := <-written; err != nil {
					t.Error(err)
				}
				_ = s.Close()
			})
		}
		exchange(stream, question, answer)
		exchange(other, answer, question)
	}
	wait.Wait()
	select {
	case err := <-waits:
		t.Fatalf("sent more than the window: %v", err)
	default:
	}
	// A reader that goes away ends the writer.
	_ = blocked.Close()
	if err := <-waits; !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	_ = stuck.Close()
	time.Sleep(20 * time.Millisecond)
	for name, c := range map[string]*Connection{"here": here, "there": there} {
		c.mu.Lock()
		if len(c.streams) != 0 {
			t.Errorf("%s: %d streams are left", name, len(c.streams))
		}
		c.mu.Unlock()
	}
}

func TestBrokenConnection(t *testing.T) {
	here, there, end := pair(t)
	stream, err := here.Open()
	if err != nil {
		t.Fatal(err)
	}
	other, err := there.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write([]byte("last")); err != nil {
		t.Fatal(err)
	}
	failed := make(chan error, 2)
	go func() { _, err := other.Write(make([]byte, 2*window)); failed <- err }()
	go func() { _, err := there.Accept(); failed <- err }()
	time.Sleep(10 * time.Millisecond)
	_ = end.Close()
	for range 2 {
		if err := <-failed; err == nil {
			t.Fatal("no error")
		}
	}
	// What arrived before can still be read.
	got := make([]byte, 10)
	if n, err := other.Read(got); err != nil || string(got[:n]) != "last" {
		t.Fatalf("%q %v", got[:n], err)
	}
	if _, err := other.Read(got); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("a broken stream looks complete: %v", err)
	}
	if _, err := here.Open(); err == nil {
		t.Fatal("opened a stream on a broken connection")
	}
}

func TestInvalidFrames(t *testing.T) {
	for name, frames := range map[string][]byte{
		"size":    {opens, 0, 0, 0, 1, 0, 0, 0, 0, carries, 0, 0, 0, 1, 0xff, 0, 0, 0},
		"unknown": {opens, 0, 0, 0, 1, 0, 0, 0, 0, 9, 0, 0, 0, 1, 0, 0, 0, 0},
	} {
		c := New(struct {
			io.Reader
			io.Writer
		}{io.MultiReader(bytes.NewReader(frames), neverEnding{}), io.Discard})
		select {
		case <-c.Done():
		case <-time.After(5 * time.Second):
			t.Fatal(name + ": accepted")
		}
		if fmt.Sprint(c.Err()) == "" {
			t.Fatal(name)
		}
	}
}

type neverEnding struct{}

func (neverEnding) Read([]byte) (int, error) { select {} }
