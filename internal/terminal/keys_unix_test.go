//go:build linux || darwin

package terminal

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A pipe carries the same bytes as a terminal, so key decoding needs no pty.
func TestKeysDecodeTypedBytes(t *testing.T) {
	character := func(r rune) Key { return Key{Code: KeyRune, Rune: r} }
	for _, row := range []struct {
		name  string
		typed string
		want  []Key
	}{
		{"arrows", "\x1b[A\x1b[B", []Key{{Code: KeyUp}, {Code: KeyDown}}},
		{"application arrows", "\x1bOA\x1bOB", []Key{{Code: KeyUp}, {Code: KeyDown}}},
		{"arrows with a modifier", "\x1b[1;5A", []Key{{Code: KeyUp}}},
		{"other keys are ignored", "\x1b[C\x1b[3~\x1b[200~\x1bx\t\x01\x1a\r", []Key{{Code: KeyEnter}}},
		{"enter and backspace", "\n\r\x7f\b", []Key{{Code: KeyEnter}, {Code: KeyEnter}, {Code: KeyBackspace}, {Code: KeyBackspace}}},
		{"characters", "aZ 상😀", []Key{character('a'), character('Z'), character(' '), character('상'), character('😀')}},
		{"invalid UTF-8 is ignored", "\xff\xc3(b", []Key{character('b')}},
		{"escape", "\x1b", []Key{{Code: KeyEscape}}},
		{"two escapes", "\x1b\x1b", []Key{{Code: KeyEscape}}},
	} {
		t.Run(row.name, func(t *testing.T) {
			keys, writer := pipeKeys(t)
			if _, err := writer.WriteString(row.typed); err != nil {
				t.Fatal(err)
			}
			for i, want := range row.want {
				got, err := keys.Next(context.Background())
				if err != nil || got != want {
					t.Fatalf("key %d = %+v, %v; want %+v", i, got, err, want)
				}
			}
		})
	}
}

func TestKeysStop(t *testing.T) {
	keys, writer := pipeKeys(t)
	_, _ = writer.WriteString("\x03")
	if _, err := keys.Next(context.Background()); !errors.Is(err, ErrInterrupted) {
		t.Fatalf("Ctrl-C returned %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := keys.Next(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > time.Second {
		t.Fatalf("canceled read returned %v after %s", err, time.Since(started))
	}
	_ = writer.Close()
	if _, err := keys.Next(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("closed input returned %v", err)
	}
}

func pipeKeys(t *testing.T) (*Keys, *os.File) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	fd := int(reader.Fd())
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	return &Keys{fd: fd}, writer
}
