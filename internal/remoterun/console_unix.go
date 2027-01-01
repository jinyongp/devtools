//go:build !windows

package remoterun

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"reflect"
	"sync"
	"syscall"
	"time"

	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/terminal"
	"golang.org/x/sys/unix"
)

// console is the three streams here, and the terminal that is behind some of
// them.
type console struct {
	in         io.Reader
	out, err   io.Writer
	screen     *os.File
	input      *os.File
	inTerminal bool
	outputs    [3]io.Writer
	// plain shows the output of programs as it is.
	plain bool
	// opened is a terminal that none of the streams is.
	opened *os.File

	broken, events chan os.Signal
	// wake ends the wait for input, and idle is closed when nobody reads it.
	wake [2]*os.File
	idle chan struct{}

	mu sync.Mutex
	// entered is set while every key goes to the command. restore is the way
	// back.
	entered bool
	restore func()
	// paused is set while the job is stopped, and over after the command.
	paused, over bool
}

// openConsole finds out which streams are a terminal.
func openConsole(in io.Reader, out, diagnostic io.Writer) (*console, error) {
	c := &console{in: in, out: out, err: diagnostic, outputs: [3]io.Writer{nil, out, diagnostic}}
	if file, ok := in.(*os.File); ok {
		c.input, c.inTerminal = file, process.OutputTTY(file)
	}
	_, direct := diagnostic.(*os.File)
	c.plain = c.inTerminal && process.OutputTTY(out) && direct
	switch {
	case process.OutputTTY(out):
		c.screen = out.(*os.File)
	case process.OutputTTY(diagnostic):
		c.screen = diagnostic.(*os.File)
	case c.inTerminal:
		// It shows what is typed.
		c.opened, _ = os.OpenFile("/dev/tty", os.O_WRONLY|syscall.O_NOCTTY, 0)
		c.screen = c.opened
	}
	if c.screen != nil {
		c.outputs[toTerminal] = c.screen
	}
	var err error
	if c.wake[0], c.wake[1], err = os.Pipe(); err != nil {
		return nil, err
	}
	// Writing to a closed pipe returns an error instead of ending this process.
	c.broken = make(chan os.Signal, 1)
	signal.Notify(c.broken, syscall.SIGPIPE)
	return c, nil
}

// describe tells the other side what the streams are.
func (c *console) describe(s *start) {
	s.Input, s.Output, s.Errors = c.inTerminal, process.OutputTTY(c.out), process.OutputTTY(c.err)
	s.Joined = samePlace(c.out, c.err)
	if !s.Input && !s.Output && !s.Errors {
		return
	}
	s.Size = c.size()
	from := c.screen
	if c.inTerminal {
		from = c.input
	}
	modes, err := terminal.Modes(from)
	if err != nil {
		return
	}
	for i := range modes {
		// The terminal here turns line ends into what the screen needs, unless it
		// shows the output as it is.
		if modes[i].Number == terminal.ProcessOutput && !c.plain {
			modes[i].Value = 0
		}
	}
	s.Modes = modes
}

// samePlace reports whether two writers are one, as after 2>&1.
func samePlace(a, b io.Writer) bool {
	first, isFile := a.(*os.File)
	second, isOther := b.(*os.File)
	if !isFile || !isOther {
		return a != nil && reflect.TypeOf(a).Comparable() && a == b
	}
	one, err := first.Stat()
	other, problem := second.Stat()
	if err != nil || problem != nil || !os.SameFile(one, other) {
		return false
	}
	// A system can have no number for something that is not a file.
	known, ok := one.Sys().(*syscall.Stat_t)
	return ok && known.Ino != 0
}

// hide stops showing what is typed until the command runs, which then shows it
// in its own terminal.
func (c *console) hide() {
	if !c.inTerminal || !terminal.InputInForeground(int(c.input.Fd())) {
		return
	}
	if restore, err := terminal.HideInput(c.input); err == nil {
		c.restore = restore
	}
}

func (c *console) size() terminal.Size {
	for _, file := range []*os.File{c.screen, c.input} {
		if file != nil {
			if size, err := terminal.SizeOf(file); err == nil {
				return size
			}
		}
	}
	return terminal.Size{}
}

func (c *console) target(to uint8) io.Writer { return c.outputs[to] }

// attach hands the input to the command.
func (c *console) attach(l *local, done <-chan struct{}) {
	c.events = make(chan os.Signal, 4)
	signal.Notify(c.events, syscall.SIGWINCH, syscall.SIGCONT)
	go func() {
		for {
			select {
			case event := <-c.events:
				if event == syscall.SIGCONT {
					// The shell can have changed the terminal meanwhile.
					c.mu.Lock()
					c.entered = false
					c.mu.Unlock()
					c.wakeUp()
				}
				size := c.size()
				l.order(func() { l.size = size })
			case <-done:
				return
			}
		}
	}()
	// The output that comes now needs the terminal to be ready.
	if c.inTerminal && terminal.InputInForeground(int(c.input.Fd())) {
		c.enter()
	}
	c.idle = make(chan struct{})
	go func() {
		defer close(c.idle)
		if c.input == nil {
			c.copy(l)
			return
		}
		c.read(l)
	}()
}

// detach gives the input back after the command.
func (c *console) detach() {
	signal.Stop(c.events)
	if c.input != nil {
		c.mu.Lock()
		c.over = true
		c.mu.Unlock()
		c.wakeUp()
		<-c.idle
	}
	c.leave()
}

func (c *console) close() {
	c.leave()
	signal.Stop(c.broken)
	_, _ = c.wake[0].Close(), c.wake[1].Close()
	if c.opened != nil {
		_ = c.opened.Close()
	}
}

// pause stops this job like the command, and returns when the shell continues
// it.
func (c *console) pause() {
	c.leave()
	_ = process.PauseForegroundJob()
	c.mu.Lock()
	c.paused = false
	c.mu.Unlock()
	c.wakeUp()
}

// rest gives the terminal back while nobody answers, so that Ctrl-C reaches this
// process. What is typed waits for the command.
func (c *console) rest() { c.leave() }

// goOn ends rest.
func (c *console) goOn() {
	c.mu.Lock()
	c.paused = false
	c.mu.Unlock()
	c.wakeUp()
}

// adapt follows what the command has there. An earlier process can have started
// it with other streams.
func (c *console) adapt(h *hello) {
	if c.inTerminal && !h.Input {
		// The terminal here stays as it is, and so do its keys for signals.
		c.inTerminal, c.plain = false, false
	}
	if c.outputs[toTerminal] == nil && (h.Output || h.Errors) {
		c.outputs[toTerminal] = c.out
	}
}

func (c *console) wakeUp() { _, _ = c.wake[1].Write([]byte{0}) }

// enter hands every key to the command.
func (c *console) enter() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.inTerminal || c.entered || c.paused {
		return
	}
	restore, err := terminal.PassThrough(c.input, c.plain)
	if err != nil {
		return
	}
	if c.entered = true; c.restore == nil {
		c.restore = restore
	}
}

// leave stops reading the terminal and restores it, unless the shell has it.
func (c *console) leave() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restore != nil && terminal.InputInForeground(int(c.input.Fd())) {
		c.restore()
	}
	c.restore, c.entered, c.paused = nil, false, true
}

// backgroundCheck is how often a job in the background looks whether it has the
// terminal again. No signal tells it on every system.
const backgroundCheck = 50 * time.Millisecond

// read passes the input on. It polls, so that what is typed after the command
// stays for the next program.
func (c *console) read(l *local) {
	descriptor := int(c.input.Fd())
	watched := []unix.PollFd{{Fd: int32(c.wake[0].Fd()), Events: unix.POLLIN}, {Fd: int32(descriptor), Events: unix.POLLIN}}
	buffer := make([]byte, pieceSize)
	for l.room() {
		c.mu.Lock()
		over, paused := c.over, c.paused
		c.mu.Unlock()
		if over {
			return
		}
		list, wait := watched, -1
		if paused {
			list = watched[:1]
		} else if c.inTerminal && !terminal.InputInForeground(descriptor) {
			list, wait = watched[:1], int(backgroundCheck/time.Millisecond)
		} else {
			c.enter()
		}
		watched[0].Revents, watched[1].Revents = 0, 0
		if _, err := unix.Poll(list, wait); err != nil && !errors.Is(err, unix.EINTR) {
			l.typed(nil, true)
			return
		}
		if watched[0].Revents != 0 {
			_, _ = c.wake[0].Read(buffer[:16])
			continue
		}
		if watched[1].Revents == 0 {
			continue
		}
		n, err := c.take(descriptor, buffer)
		switch {
		case errors.Is(err, unix.EINTR), errors.Is(err, unix.EAGAIN):
		case n <= 0:
			l.typed(nil, true)
			return
		default:
			l.typed(buffer[:n], false)
		}
	}
}

// take reads what is there. After this process was stopped, macOS still reports
// input that came meanwhile and that the shell has read. Without it, reading
// would stop a job in the background again, and block one in the foreground.
func (c *console) take(descriptor int, buffer []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused || c.inTerminal && !terminal.InputInForeground(descriptor) {
		return 0, unix.EAGAIN
	}
	now := []unix.PollFd{{Fd: int32(descriptor), Events: unix.POLLIN}}
	if _, err := unix.Poll(now, 0); err != nil {
		return 0, err
	}
	if now[0].Revents == 0 {
		return 0, unix.EAGAIN
	}
	return unix.Read(descriptor, buffer)
}

// copy passes on input that is not a file.
func (c *console) copy(l *local) {
	buffer := make([]byte, pieceSize)
	for l.room() {
		n, err := 0, io.EOF
		if c.in != nil {
			n, err = c.in.Read(buffer)
		}
		l.typed(buffer[:n], err != nil)
		if err != nil {
			return
		}
	}
}
