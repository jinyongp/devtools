package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Console is a console for one command that another terminal shows. What is
// written to it are the keys, and what it shows can be read.
type Console struct {
	handle        windows.Handle
	input, output *os.File

	mu     sync.Mutex
	size   windows.Coord
	closed bool
	// A new console asks where the cursor is, and no program runs in it before it
	// knows. late is set after the answer did not come from the terminal.
	answered bool
	late     time.Time

	// answers is set when the keys come from the other terminal.
	answers bool
	// first is what the console can still show before anything else. pending is
	// read but not returned.
	first   [][]byte
	pending []byte
}

var (
	cursorQuestion = []byte("\x1b[6n")
	cursorAnswer   = regexp.MustCompile(`\x1b\[[0-9]+;[0-9]+R`)
	// The console would like other keys than those of a usual terminal, and to
	// know whether the terminal is in front. Both would stay on after a command
	// that never gets to the end.
	consoleWishes = []byte("\x1b[?9001h\x1b[?1004h")
)

const (
	cursorWait = time.Second
	// A later answer is not a key.
	cursorLate = 10 * time.Second
)

// NewConsole returns a console. answers tells that the keys of the other terminal
// are written to it, so the terminal can answer the question of the console.
func NewConsole(columns, rows uint16, answers bool) (*Console, error) {
	c := &Console{size: consoleSize(columns, rows), answers: answers, first: [][]byte{cursorQuestion, consoleWishes}}
	if c.size == (windows.Coord{}) {
		c.size = windows.Coord{X: 80, Y: 25}
	}
	read, input, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	output, write, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(err, read.Close(), input.Close())
	}
	// Without the position of the cursor, it would clear the other terminal.
	err = windows.CreatePseudoConsole(c.size, windows.Handle(read.Fd()), windows.Handle(write.Fd()), windows.PSEUDOCONSOLE_INHERIT_CURSOR, &c.handle)
	// The console has its own handles of these.
	_, _ = read.Close(), write.Close()
	if err != nil {
		return nil, errors.Join(err, input.Close(), output.Close())
	}
	c.input, c.output = input, output
	if answers {
		time.AfterFunc(cursorWait, c.answer)
	} else {
		c.answer()
	}
	return c, nil
}

func consoleSize(columns, rows uint16) windows.Coord {
	if columns == 0 || rows == 0 {
		return windows.Coord{}
	}
	return windows.Coord{X: int16(min(columns, 1<<15-1)), Y: int16(min(rows, 1<<15-1))}
}

// answer tells the console that the cursor is in the last line, where it mostly
// is. Nothing happens when the terminal already answered.
func (c *Console) answer() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.answered {
		c.answered, c.late = true, time.Now().Add(cursorLate)
		_, _ = fmt.Fprintf(c.input, "\x1b[%d;1R", c.size.Y)
	}
}

// Write passes keys on.
func (c *Console) Write(keys []byte) (int, error) {
	c.mu.Lock()
	found := cursorAnswer.FindIndex(keys)
	rest := keys
	if found != nil && !c.answered {
		c.answered = true
	} else if found != nil && time.Now().Before(c.late) {
		c.late = time.Time{}
		rest = append(bytes.Clone(keys[:found[0]]), keys[found[1]:]...)
	}
	c.mu.Unlock()
	if _, err := c.input.Write(rest); err != nil {
		return 0, err
	}
	return len(keys), nil
}

// Read returns what the console shows. That ends after Close.
func (c *Console) Read(p []byte) (int, error) {
	for len(c.pending) == 0 {
		n, err := c.output.Read(p)
		if c.first == nil {
			return n, err
		}
		c.pending = c.begin(p[:n])
		if err != nil {
			c.first = nil
			if len(c.pending) == 0 {
				return 0, err
			}
		}
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

// begin returns what the other terminal gets of the first output.
func (c *Console) begin(data []byte) []byte {
	var show []byte
	held := append(c.pending, data...)
	for len(c.first) > 0 {
		next := c.first[0]
		rest, found := bytes.CutPrefix(held, next)
		if found {
			if held = rest; c.answers && &next[0] == &cursorQuestion[0] {
				show = append(show, next...)
			}
		} else if bytes.HasPrefix(next, held) {
			break
		}
		c.first = c.first[1:]
	}
	return append(show, held...)
}

// Resize follows the other terminal.
func (c *Console) Resize(columns, rows uint16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// The console draws everything again, also for the same size.
	if size := consoleSize(columns, rows); size != (windows.Coord{}) && size != c.size && !c.closed {
		c.size = size
		_ = windows.ResizePseudoConsole(c.handle, size)
	}
}

// Close tells the programs in the console to end, like the button of a window
// does. Somebody has to read meanwhile what the console still shows.
func (c *Console) Close() error {
	// A console that waits for the answer would not end.
	c.answer()
	c.mu.Lock()
	first := !c.closed
	c.closed = true
	c.mu.Unlock()
	if first {
		windows.ClosePseudoConsole(c.handle)
		return c.input.Close()
	}
	return nil
}

type consoleKey struct{}

// WithConsole lets ExecuteOwned start its command in a console. The streams of
// the command that are nil are the ones of the console.
func WithConsole(ctx context.Context, c *Console) context.Context {
	return context.WithValue(ctx, consoleKey{}, c)
}

func executionConsole(ctx context.Context) *Console {
	c, _ := ctx.Value(consoleKey{}).(*Console)
	return c
}

// consoleStreams keeps the files that the command has instead of the console.
func consoleStreams(in io.Reader, out, diagnostic io.Writer) (*nativeStreams, error) {
	s := &nativeStreams{}
	for i, stream := range []any{in, out, diagnostic} {
		file, isFile := stream.(*os.File)
		if stream != nil && !isFile {
			return nil, errors.New("a command in a console needs files as its streams")
		}
		s.files[i] = file
	}
	return s, nil
}

// attach puts a new process into the console.
func (c *Console) attach(attributes *windows.ProcThreadAttributeListContainer) error {
	// The attribute is the handle itself.
	return attributes.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, *(*unsafe.Pointer)(unsafe.Pointer(&c.handle)), unsafe.Sizeof(c.handle))
}
