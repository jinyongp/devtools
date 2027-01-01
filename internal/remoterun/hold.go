package remoterun

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/doctor"
	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/storageerr"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/wire"
)

// holder is the process that holds one command on the host. It has its own
// session, so the command goes on when the connection breaks.
type holder struct {
	home      home
	program   string
	directory string
	token     string
	// cancel ends the command.
	cancel context.CancelCauseFunc

	mu sync.Mutex
	// changed wakes everything that waits for a change of the fields below.
	changed *sync.Cond
	client  *client
	folder  Folder
	start   *start
	output  outbox
	// input is what the command did not take yet. received and taken count all of
	// it.
	input           []byte
	received, taken int64
	inputEnded      bool
	// signaled counts the signals from the other side.
	signaled int
	// closed are the places that nobody reads any more.
	closed map[uint8]func()
	size   func(order)
	// suspended counts how often the command stopped, and resumed how many of
	// those are over.
	suspended, resumed int
	started            *started
	refused            *refusal
	ended              *outcome
	gone               *gone
	asked              []*question
	// secrets are the values that the command, or a "dvt run" in it, got.
	secrets  []string
	finished bool
	// forgotten is set when nothing of the command has to stay.
	forgotten bool
}

// client is the other side while it is connected.
type client struct {
	connection net.Conn
	stream     *wire.Stream
	// shown is the offset of the output that was sent, -1 until the other side
	// tells where to begin.
	shown int64
	// The rest of it was sent, too.
	hello, started, over bool
	taken                int64
	suspended, asked     int
}

// question is a request for values.
type question struct {
	request  valuesRequest
	answer   chan valuesAnswer
	answered bool
}

// firstWait is how long a holder waits for the process that started it, which
// connects at once.
const firstWait = 10 * time.Second

func hold(parent context.Context) error {
	place, program, err := currentHome()
	if err != nil {
		return err
	}
	id, sender, _ := strings.Cut(os.Getenv(holdVariable), " ")
	_, _ = os.Unsetenv(holdVariable), os.Unsetenv(programVariable)
	if !runID.MatchString(id) {
		return errors.New("invalid arguments")
	}
	if err := leadSession(); err != nil {
		return err
	}
	// Ctrl-C in the terminal of the command also gets here. Only the end of the
	// system ends this process before somebody has the result.
	ctx, stop := context.WithCancel(context.WithoutCancel(parent))
	defer stop()
	command, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	h := &holder{home: place, program: program, directory: place.run(id), token: rand.Text(), cancel: cancel, closed: map[uint8]func(){}}
	h.changed = sync.NewCond(&h.mu)
	go func() {
		for received := range signals {
			if received != syscall.SIGQUIT {
				cancel(process.SignalError{Signal: received.(syscall.Signal)})
			}
			if received == syscall.SIGTERM {
				h.change(func() { h.finished = true })
			}
		}
	}()
	release, err := remote.Hold(ctx, filepath.Dir(program), sender)
	if err != nil {
		return err
	}
	defer release()
	if _, err := os.Lstat(h.directory); err != nil {
		// Nobody wants the command any more. Locking would create it again.
		return err
	}
	release, err = maintenance.LockShared(ctx, filepath.Join(h.directory, "lock"))
	if err != nil {
		return err
	}
	defer func() {
		release()
		if h.forgotten {
			// Windows keeps the files of a lock until then.
			_ = os.RemoveAll(h.directory)
		}
	}()
	var listener net.Listener
	if err := atSocket(h.directory, func(address string) error {
		listener, err = net.Listen("unix", address)
		return err
	}); err != nil {
		return err
	}
	// The address can be a relative one.
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go h.answer(ctx, connection)
		}
	}()
	time.AfterFunc(firstWait, func() { h.change(func() { h.finished = h.finished || h.client == nil && h.start == nil }) })
	if begin := h.wait(); begin != nil {
		h.execute(command, *begin)
		// Later, only the exit code is left.
		time.AfterFunc(keepUnused, func() { h.change(func() { h.finished = h.finished || h.client == nil }) })
		if h.refused != nil {
			h.expire()
		}
	}
	h.mu.Lock()
	for !h.finished {
		h.changed.Wait()
	}
	last := h.client
	h.mu.Unlock()
	if last != nil {
		_ = last.connection.Close()
	}
	return nil
}

// change updates the state and wakes everything that waits for it.
func (h *holder) change(update func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	update()
	h.changed.Broadcast()
}

// wait returns the command, or nil when there will be none.
func (h *holder) wait() *start {
	h.mu.Lock()
	defer h.mu.Unlock()
	for h.start == nil && !h.finished {
		h.changed.Wait()
	}
	if h.finished {
		h.end()
		return nil
	}
	return h.start
}

// answer serves a connection to the socket.
func (h *holder) answer(ctx context.Context, connection net.Conn) {
	defer connection.Close()
	o, err := readOpening(connection)
	if err != nil {
		return
	}
	switch o.Kind {
	case pathStream:
		_, _ = io.WriteString(connection, os.Getenv("PATH"))
	case valuesStream:
		h.ask(o.Token, connection)
	case runStream:
		h.attend(o.Folder, connection)
	case withdrawStream:
		h.change(func() {
			if h.start == nil {
				h.gone = &gone{}
			}
		})
	case stopStream:
		h.stop()
	case forgetStream:
		// Somebody who is still connected lost that connection without a sign.
		h.change(func() {
			if h.ended != nil || h.refused != nil {
				h.end()
			}
		})
	}
}

// stop ends the command and waits for that. Somebody who is connected still gets
// the result.
func (h *holder) stop() {
	h.cancel(process.SignalError{Signal: syscall.SIGTERM})
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.start == nil && h.client == nil {
		h.end()
	}
	for h.ended == nil && h.refused == nil && !h.finished {
		h.changed.Wait()
	}
	if h.client == nil && !h.finished {
		h.end()
	}
	h.changed.Broadcast()
}

// attend follows the other side until its connection ends. A new connection
// replaces an earlier one, which can be dead without a sign of it.
func (h *holder) attend(folder Folder, connection net.Conn) {
	c := &client{connection: connection, stream: wire.New(connection), shown: -1}
	accepted := false
	h.change(func() {
		if h.finished {
			return
		}
		if accepted = true; h.client != nil {
			_ = h.client.connection.Close()
		}
		h.client, h.folder = c, folder
	})
	if !accepted {
		// This process ends just now. Without an answer, the other side looks again
		// for what is left.
		return
	}
	go h.report(c)
	for {
		var o order
		if err := c.stream.Receive(&o); err != nil {
			break
		}
		h.change(func() {
			if h.client == c {
				h.take(c, o)
			}
		})
	}
	h.leave(c)
}

// leave forgets a connection that ended.
func (h *holder) leave(c *client) {
	_ = c.connection.Close()
	h.change(func() {
		if h.client != c {
			return
		}
		h.client = nil
		if h.start == nil {
			h.end()
		} else if h.refused != nil {
			h.expire()
		}
		h.output.shrink()
	})
}

// expire forgets a command that did not run. Somebody who lost the connection
// just before can still ask why.
func (h *holder) expire() {
	time.AfterFunc(firstWait, func() {
		h.change(func() {
			if h.client == nil {
				h.end()
			}
		})
	})
}

// end forgets the command.
func (h *holder) end() {
	h.finished, h.forgotten = true, true
	_ = os.RemoveAll(h.directory)
}

// take follows an order while the state is locked.
func (h *holder) take(c *client, o order) {
	switch {
	case o.Start != nil && h.gone != nil:
		// Somebody knows already that it does not start.
	case o.Start != nil && h.start == nil:
		h.start, c.shown = o.Start, 0
		for _, v := range o.Start.Values {
			if v.Secret {
				h.secrets = append(h.secrets, v.Value)
			}
		}
	case o.Start != nil:
		// It runs already. Nothing starts twice.
		c.shown = 0
	case o.Attach != nil:
		c.shown = o.Attach.Seen
		if h.start == nil {
			// This connection replaced the one that could have started it.
			h.gone = &gone{}
		}
	}
	if o.Input != nil {
		// A part of it can be here from an earlier connection.
		if skip := h.received - o.Input.At; skip >= 0 && skip < int64(len(o.Input.Data)) {
			h.input = append(h.input, o.Input.Data[skip:]...)
			h.received += int64(len(o.Input.Data)) - skip
		}
	}
	h.inputEnded = h.inputEnded || o.InputEnd
	for _, place := range o.Closed {
		if closePlace := h.closed[place]; closePlace != nil {
			closePlace()
		}
		if place != toTerminal {
			h.closed[place] = func() {}
		}
	}
	if number, known := signals[o.Signal]; known {
		h.signaled++
		h.cancel(process.SignalError{Signal: number})
	}
	if o.Size != nil && h.size != nil {
		h.size(o)
	} else if o.Size != nil && h.start != nil {
		h.start.Size = *o.Size
	}
	h.resumed = max(h.resumed, min(o.Resume, h.suspended))
	if o.Seen > 0 {
		h.output.seen(o.Seen)
	}
	if o.Values != nil {
		for _, q := range h.asked {
			if q.request.ID == o.Values.ID && !q.answered {
				q.answered = true
				h.secrets = append(h.secrets, o.Values.secrets()...)
				q.answer <- *o.Values
			}
		}
	}
	if o.Received && (h.ended != nil || h.refused != nil) {
		h.end()
	}
}

// signals are those that one side passes on to the other.
var signals = map[string]syscall.Signal{"HUP": syscall.SIGHUP, "INT": syscall.SIGINT, "TERM": syscall.SIGTERM, "KILL": syscall.SIGKILL}

// report tells the other side what changed.
func (h *holder) report(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for h.client == c {
		list := h.news(c)
		if len(list) == 0 {
			h.changed.Wait()
			continue
		}
		h.mu.Unlock()
		var err error
		for _, r := range list {
			err = errors.Join(err, c.stream.Send(r))
		}
		err = errors.Join(err, c.stream.Flush())
		if err != nil {
			h.leave(c)
		}
		h.mu.Lock()
	}
}

// newsLimit is how much output is sent before other news get a turn.
const newsLimit = 1 << 20

func (h *holder) news(c *client) []report {
	list := []report{}
	if !c.hello {
		c.hello = true
		greeting := &hello{Version: messageVersion, Received: h.received, Signals: h.signaled, Running: h.ended == nil && h.refused == nil}
		if h.start != nil {
			greeting.Input, greeting.Output, greeting.Errors = h.start.Input, h.start.Output, h.start.Errors
			greeting.Secrets = h.secrets
		}
		list = append(list, report{Hello: greeting})
	}
	if h.gone != nil && !c.over {
		c.over = true
		list = append(list, report{Gone: h.gone})
	}
	if c.shown < 0 {
		return list
	}
	if h.started != nil && !c.started {
		c.started = true
		list = append(list, report{Started: h.started})
	}
	if c.taken != h.taken {
		c.taken = h.taken
		list = append(list, report{Taken: h.taken})
	}
	for size := 0; size < newsLimit; {
		next, more := h.output.after(c.shown)
		if !more {
			break
		}
		if next.At > c.shown {
			list = append(list, report{Lost: next.At - c.shown})
		}
		list = append(list, report{Output: &next})
		c.shown = next.At + int64(len(next.Data))
		size += len(next.Data)
	}
	if c.suspended != h.suspended {
		c.suspended = h.suspended
		if h.resumed < h.suspended {
			list = append(list, report{Suspended: h.suspended})
		}
	}
	for ; c.asked < len(h.asked); c.asked++ {
		if q := h.asked[c.asked]; !q.answered {
			list = append(list, report{Values: &q.request})
		}
	}
	if !c.over && c.shown >= h.output.end && (h.refused != nil || h.ended != nil) {
		c.over = true
		list = append(list, report{Refused: h.refused, Ended: h.ended})
	}
	return list
}

// write keeps output for the other side. It waits while the other side is there
// but has not read what was sent before, as a slow terminal does.
func (h *holder) write(to uint8, data []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for h.output.full() && h.client != nil && !h.finished {
		h.changed.Wait()
	}
	h.output.add(to, data)
	if h.client == nil || h.finished {
		h.output.shrink()
	}
	h.changed.Broadcast()
}

// refuse ends a command that did not start.
func (h *holder) refuse(r refusal) { h.change(func() { h.refused = &r }) }

// execute runs the command and keeps its result.
func (h *holder) execute(ctx context.Context, s start) {
	h.mu.Lock()
	id, name := h.folder.ID, h.folder.Name
	h.mu.Unlock()
	folder := foldersync.Remote{Directory: h.home.work(id), Name: name}
	for _, lock := range []string{h.home.used(id), h.home.running(id)} {
		release, err := use(ctx, lock)
		if err != nil {
			h.refuse(refusal{Failure: failureOf(unheld(err))})
			return
		}
		defer release()
	}
	directory := filepath.Join(folder.Folder(), filepath.FromSlash(s.Directory))
	environment, left := h.environment(s, folder.Folder(), directory)
	if failure := process.ValidateExecInput(s.Arguments, environment); failure != nil {
		h.refuse(refusal{Failure: failureOf(failure)})
		return
	}
	if checks := check(ctx, s, directory, environment); doctor.State(checks) != "ready" {
		body, err := json.Marshal(checks)
		if err != nil {
			h.refuse(refusal{Failure: failureOf(unheld(err))})
			return
		}
		h.refuse(refusal{Checks: body})
		return
	}
	known := record{Version: messageVersion, Folder: id, Name: s.Name, Outputs: folder.Existing(s.Outputs), Started: time.Now()}
	if err := known.write(context.WithoutCancel(ctx), h.directory); err != nil {
		h.refuse(refusal{Failure: failureOf(unheld(err))})
		return
	}
	// From here on, its result counts. That is settled before it starts.
	if err := claim(h.directory); errors.Is(err, os.ErrExist) {
		// Somebody knows already that it does not start.
		h.change(func() { h.gone, h.refused = &gone{}, &refusal{} })
		return
	} else if err != nil {
		h.refuse(refusal{Failure: failureOf(unheld(err))})
		return
	}
	e, err := openStreams(s)
	if err != nil {
		h.refuse(refusal{Failure: failureOf(unheld(err))})
		return
	}
	h.home.keepSpare()
	h.connect(e)
	pumps := h.pump(e)
	code, failure := process.ExecuteOwned(h.own(ctx, e), s.Arguments, directory, environment, e.in, e.out, e.errors, func() *protocol.Error {
		h.change(func() { h.started = &started{Left: left} })
		return nil
	})
	e.close()
	if h.started == nil {
		// Only this goroutine sets it.
		if failure == nil {
			// Windows only tells the exit code of a command that was stopped before.
			failure = protocol.NewError("canceled", "Execution canceled.", 130, nil)
		}
		h.refuse(refusal{Failure: failureOf(failure)})
		return
	}
	over := time.Now()
	for _, p := range pumps {
		h.finish(p, over)
	}
	known.Ended, known.Exit = true, code
	if failure != nil {
		known.Exit = failure.ExitCode
	}
	h.mu.Lock()
	known.Output = h.output.end
	h.mu.Unlock()
	h.home.useSpare()
	// Without the record, the result is only in this process.
	_ = known.write(context.WithoutCancel(ctx), h.directory)
	h.change(func() { h.ended = &outcome{Code: code, Failure: failureOf(failure)} })
}

func unheld(err error) *protocol.Error {
	if err == nil {
		return nil
	}
	reason := err.Error()
	var private *storageerr.Error
	var system syscall.Errno
	if errors.As(err, &private) && errors.As(err, &system) {
		// A private failure does not tell the cause, such as a full disk.
		reason += ": " + system.Error()
	}
	return protocol.NewError("remote_not_ready", "devtools cannot hold a command there: "+reason+".", 3, nil)
}

// connect lets the orders reach the streams of the command.
func (h *holder) connect(e *ends) {
	h.change(func() {
		if e.resize != nil {
			h.size = func(o order) { e.resize(*o.Size) }
			e.resize(h.start.Size)
		}
		for _, source := range e.outputs {
			if h.closed[source.to] != nil {
				_ = source.file.Close()
			} else if source.to != toTerminal {
				h.closed[source.to] = func() { _ = source.file.Close() }
			}
		}
	})
	go h.feed(e)
}

// feed passes the input on.
func (h *holder) feed(e *ends) {
	for {
		h.mu.Lock()
		for len(h.input) == 0 && !h.inputEnded {
			h.changed.Wait()
		}
		data := h.input
		h.input = nil
		h.mu.Unlock()
		if len(data) == 0 {
			if e.endInput != nil {
				e.endInput()
			}
			return
		}
		// A command that ended or closed its input takes the rest without reading.
		_, _ = e.input.Write(data)
		h.change(func() { h.taken += int64(len(data)) })
	}
}

// pump copies one source of output.
type pump struct {
	done chan struct{}
	// ends is set when its output ends for sure.
	ends bool
	// waiting is the time since when it waits for output, 0 while it has some.
	waiting atomic.Int64
}

func (h *holder) pump(e *ends) []*pump {
	list := []*pump{}
	for _, source := range e.outputs {
		p := &pump{done: make(chan struct{}), ends: e.console != nil && source.to == toTerminal}
		list = append(list, p)
		go func() {
			defer close(p.done)
			buffer := make([]byte, pieceSize)
			for {
				p.waiting.Store(time.Now().UnixNano())
				n, err := source.file.Read(buffer)
				p.waiting.Store(0)
				h.write(source.to, buffer[:n])
				if err != nil {
					_ = source.file.Close()
					return
				}
			}
		}()
	}
	return list
}

const (
	// quiet is how long no output has to come after the command ended, when a
	// process that it left behind still holds its streams.
	quiet = 100 * time.Millisecond
	// noisy is how long the output of such a process is followed.
	noisy = 2 * time.Second
	// consoleEnd is for a console. It is another process, which can have to wait
	// for its turn on a busy computer.
	consoleEnd = 10 * time.Second
	pumpCheck  = 10 * time.Millisecond
)

// finish waits until everything that the command wrote is here. On a busy
// computer, some of it can still wait to be read when the command is over.
func (h *holder) finish(p *pump, over time.Time) {
	silent, limit := quiet, noisy
	if p.ends {
		silent, limit = consoleEnd, consoleEnd
	}
	for followed := time.Duration(0); followed < limit; {
		select {
		case <-p.done:
			return
		case <-time.After(pumpCheck):
		}
		if since := p.waiting.Load(); since != 0 {
			if time.Since(time.Unix(0, max(since, over.UnixNano()))) > silent {
				return
			}
			followed += pumpCheck
		}
	}
}

// pause is called when the command stopped, as with Ctrl-Z. It returns when the
// other side goes on, or is gone.
func (h *holder) pause(ctx context.Context) {
	stop := context.AfterFunc(ctx, func() { h.change(func() {}) })
	defer stop()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.client == nil {
		return
	}
	h.suspended++
	number := h.suspended
	h.changed.Broadcast()
	for h.resumed < number && h.client != nil && ctx.Err() == nil {
		h.changed.Wait()
	}
	h.resumed = max(h.resumed, number)
}

// environment returns the variables of the command, and the names of those from
// the other side that stay out.
func (h *holder) environment(s start, folder, directory string) (environment, left []string) {
	sent, left := received(s.Environment, s.Roots, folder)
	over := map[string]string{}
	for _, item := range sent {
		name, value, _ := strings.Cut(item, "=")
		over[name] = value
	}
	for _, v := range s.Values {
		over[v.Name] = v.Value
	}
	nickname(h.program)
	environment = process.Environment(os.Environ(), over)
	search := ""
	for _, item := range environment {
		if name, value, _ := strings.Cut(item, "="); sameVariable(name, "PATH") {
			search = value
		}
	}
	// Strings always have a JSON form.
	member, _ := json.Marshal(membership{Token: h.token, Directory: h.directory, Root: s.IsolatedRoot})
	return process.Environment(environment, map[string]string{
		"PATH":                   filepath.Dir(h.program) + string(filepath.ListSeparator) + search,
		"PWD":                    directory,
		"DEVTOOLS_ISOLATED_ROOT": h.home.data(),
		runVariable:              string(member),
	}), left
}

// check looks for the tools of the command.
func check(ctx context.Context, s start, directory string, environment []string) []doctor.Check {
	in := doctor.Input{
		Command: s.Name, Args: s.Arguments, Directory: directory, Environment: environment, Executable: s.Arguments[0],
		ExecutableOffset: s.Requirements.Offset, Profile: s.Requirements.Profile, Env: s.Requirements.Env,
		Requirements: project.Requirements{Tools: s.Requirements.Tools}, Inject: len(s.Values) > 0,
		Registration: map[string]values.Kind{}, RegistrationKnown: true, Public: map[string]string{},
		Source: func(path []string) configcontract.Source {
			return configcontract.Source{Kind: remoteSource, Path: path}
		},
	}
	for _, v := range s.Values {
		in.Registration[v.Name] = values.Variable
		if v.Secret {
			in.Registration[v.Name] = values.Secret
		} else {
			in.Public[v.Name] = v.Value
		}
	}
	return doctor.CheckRequirements(ctx, in)
}

// remoteSource marks a place in devtools.toml that the other side looks up.
const remoteSource = "remote"

// ask passes a request for values on and waits for the answer, also while
// nobody is connected.
func (h *holder) ask(token string, connection net.Conn) {
	s := wire.New(connection)
	var request ValuesRequest
	if err := s.Receive(&request); err != nil {
		return
	}
	reply := valuesAnswer{Failure: failureOf(protocol.NewError("remote_values_refused", "Only a command that devtools runs here gets values.", 3, nil))}
	if subtle.ConstantTimeCompare([]byte(token), []byte(h.token)) == 1 {
		q := &question{answer: make(chan valuesAnswer, 1)}
		h.change(func() {
			q.request = valuesRequest{ID: len(h.asked), ValuesRequest: request}
			h.asked = append(h.asked, q)
		})
		reply = <-q.answer
	}
	_ = errors.Join(s.Send(reply), s.Flush())
}

// ends are the streams of a command.
type ends struct {
	// in, out and errors belong to the command.
	in, out, errors *os.File
	// input takes what the other side sends. endInput tells the command that no
	// more follows, nil for a terminal.
	input    io.Writer
	endInput func()
	outputs  []source
	// terminal is set when the input is a terminal, and resize when one of the
	// three is.
	terminal bool
	resize   func(size terminalSize)
	// console is the one of a command on Windows that has one.
	console io.Closer
}

type source struct {
	to   uint8
	file io.ReadCloser
}

// close ends this side of what the command had.
func (e *ends) close() {
	for i, file := range []*os.File{e.in, e.out, e.errors} {
		if file != nil && !slices.Contains([]*os.File{e.in, e.out, e.errors}[:i], file) {
			_ = file.Close()
		}
	}
	if e.endInput != nil {
		e.endInput()
	}
	if e.console != nil {
		_ = e.console.Close()
	}
}
