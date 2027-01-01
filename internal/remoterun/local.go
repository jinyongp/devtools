//go:build !windows

package remoterun

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/doctor"
	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/gitsync"
	"github.com/jinyongp/devtools/internal/mux"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/terminal"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/wire"
)

// Project is a folder here whose commands run on a host.
type Project struct {
	Folder string
	// Private holds what is remembered about the copy on this host, and Kept
	// receives its versions of files that also changed here.
	Private, Kept string
	// Host is how messages call the host.
	Host string
	// Exclude are the patterns of remote.exclude, which apply below ExcludeRoot.
	Exclude     []string
	ExcludeRoot string
	// Index is the file that Git gave to the hook that started this process.
	Index string
}

// Command is what runs in the copy.
type Command struct {
	// Name is "" for a program that the project does not define.
	Name      string
	Arguments []string
	// Directory is a path in the folder.
	Directory string
	// Environment is the one of the shell here, and Values are put in on top.
	Environment []string
	Values      []Value
	// Inputs and Outputs are ignored files to send and to get back. Declared are
	// the inputs of all commands of the project.
	Inputs, Declared, Outputs []string
	Profile, Env              string
	// IsolatedRoot is where devtools here has its storage, "" for the usual place.
	IsolatedRoot string
	Tools        map[string]project.Tool
	// Offset is where the program is in the arguments of devtools.
	Offset *int
	// Source finds a setting in devtools.toml.
	Source func(path []string) configcontract.Source
	// Answer reads values for a "dvt run" that the command starts. ProfileOf
	// finds the profile that a name there means here. Only Profile gets an answer.
	Answer    func(context.Context, ValuesRequest) (*values.Snapshot, *protocol.Error)
	ProfileOf func(name string) (string, *protocol.Error)
}

// Exchanged is what an exchange did.
type Exchanged struct {
	Files foldersync.Result
	Git   gitsync.Result
}

// Result is how a command ended.
type Result struct {
	// Started is set when the command ran, and Code is its exit code.
	Started bool
	Code    int
	// Left are variables that name something which exists only here.
	Left []string
	// Lost is how much output is gone, because nobody was connected.
	Lost int64
	// OutputFailure tells why the output could not be written here. It is nil when
	// the reader of a pipe had enough.
	OutputFailure error
	// Sent is the exchange before the command, and Received the one after it.
	Sent, Received Exchanged
}

// ErrUnknown reports a command whose connection broke after it may have
// started.
var ErrUnknown = errors.New("the connection ended and the result of the command is unknown")

// Run is a command that is ready to be sent.
type Run struct {
	project  Project
	command  Command
	folder   Folder
	start    start
	prepared *transfer
}

// transfer is this side of an exchange.
type transfer struct {
	files   *foldersync.Exchange
	git     *gitsync.Exchange
	settled result[foldersync.Files]
	// shown ends the messages about waiting.
	mu    sync.Mutex
	shown []func()
}

// Prepare reads the folder, which finds most problems before there is a
// connection. The caller must call Close.
func (p Project) Prepare(ctx context.Context, c Command) (*Run, error) {
	sum := sha256.Sum256([]byte(p.Folder))
	name := filepath.Base(p.Folder)
	if name == "/" {
		name = "root"
	}
	roots := p.roots(c)
	r := &Run{project: p, command: c, folder: Folder{ID: hex.EncodeToString(sum[:8]), Name: name}}
	r.start = start{
		Name: c.Name, Arguments: c.Arguments, Directory: c.Directory, Environment: Variables(c.Environment, roots), Roots: roots,
		IsolatedRoot: c.IsolatedRoot, Values: c.Values, Outputs: c.Outputs, Requirements: requirements{Profile: c.Profile, Env: c.Env, Tools: c.Tools, Offset: c.Offset},
	}
	// Reading it means changing it. Files of devtools do not depend on it.
	r.start.Umask = syscall.Umask(0)
	syscall.Umask(r.start.Umask)
	var err error
	r.prepared, err = p.prepare(ctx, c)
	return r, err
}

// roots returns the paths of the folder, the real one and the one that the
// shell shows when a link leads there.
func (p Project) roots(c Command) []string {
	roots := []string{p.Folder}
	for _, item := range c.Environment {
		shown, found := strings.CutPrefix(item, "PWD=")
		if !found {
			continue
		}
		for directory := shown; filepath.IsAbs(directory) && directory != "/"; directory = filepath.Dir(directory) {
			here, err := os.Stat(directory)
			folder, problem := os.Stat(p.Folder)
			if err == nil && problem == nil && os.SameFile(here, folder) {
				if directory != p.Folder {
					roots = append(roots, directory)
				}
				break
			}
		}
	}
	return roots
}

// Close ends a run that was not executed.
func (r *Run) Close() {
	if r.prepared != nil {
		r.prepared.files.Close()
		r.prepared = nil
	}
}

func (p Project) prepare(ctx context.Context, c Command) (*transfer, error) {
	t := &transfer{settled: newResult[foldersync.Files]()}
	waiting := func(what string) {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.shown = append(t.shown, progress.Begin(ctx, what))
	}
	rules := foldersync.Rules{Exclude: p.Exclude, ExcludeRoot: p.ExcludeRoot}
	t.git = gitsync.Local{
		Folder: p.Folder, Private: p.Private, Lock: filepath.Join(p.Private, "lock"), Remote: p.Host, Index: p.Index,
		Excluded: rules.Excluder(), Settled: t.settled.wait,
		Waiting: func(lock string) {
			if lock != "" {
				waiting("Waiting for another Git command, which holds " + lock)
			} else {
				waiting("Waiting for another transfer to " + p.Host)
			}
		},
	}.Begin(ctx)
	rules.Open = t.git.Open
	var err error
	t.files, err = foldersync.Local{
		Folder: p.Folder, Private: p.Private, Kept: p.Kept,
		Waiting: func() { waiting("Waiting for another transfer to " + p.Host) },
		Settled: func(files foldersync.Files) { t.settled.set(files, nil) },
	}.Prepare(ctx, foldersync.Request{Rules: rules, Inputs: c.Inputs, Declared: c.Declared, Outputs: c.Outputs})
	t.hide()
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (t *transfer) hide() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, end := range t.shown {
		end()
	}
	t.shown = nil
}

// run makes the folder and its copy equal.
func (t *transfer) run(ctx context.Context, connection *mux.Connection, o opening) (Exchanged, error) {
	defer t.files.Close()
	defer t.hide()
	moved := Exchanged{}
	open := func(kind string) (*mux.Stream, error) {
		o.Kind = kind
		stream, err := connection.Open()
		if err == nil {
			err = writeOpening(stream, o)
		}
		return stream, err
	}
	files, err := open(filesStream)
	if err != nil {
		return moved, err
	}
	git, err := open(gitStream)
	if err != nil {
		return moved, err
	}
	stop := context.AfterFunc(ctx, func() { _, _ = files.Close(), git.Close() })
	defer stop()
	var filesErr, gitErr error
	wait := sync.WaitGroup{}
	wait.Go(func() {
		moved.Files, filesErr = t.files.Run(ctx, files)
		t.settled.set(foldersync.Files{}, errors.Join(filesErr, errors.New("the files were not exchanged")))
		_ = files.Close()
	})
	wait.Go(func() {
		moved.Git, gitErr = t.git.Run(git)
		_ = git.Close()
	})
	wait.Wait()
	if ctx.Err() != nil && (filesErr != nil || gitErr != nil) {
		return moved, context.Cause(ctx)
	}
	if filesErr != nil {
		// The other one only follows from it.
		return moved, filesErr
	}
	return moved, gitErr
}

// Connection is a connection to devtools on the host.
type Connection interface {
	io.ReadWriter
	Close()
}

// Execute sends the folder, runs the command, and gets back what it changed. The
// command sees the given streams as a local one would.
func (r *Run) Execute(ctx context.Context, connection Connection, in io.Reader, out, diagnostic io.Writer) (Result, error) {
	defer connection.Close()
	streams := mux.New(connection)
	id := make([]byte, 16)
	// Read never fails.
	_, _ = rand.Read(id)
	o := opening{Kind: runStream, Folder: r.folder, Exchange: 1, Run: hex.EncodeToString(id), New: true}
	stream, err := streams.Open()
	if err == nil {
		err = writeOpening(stream, o)
	}
	if err != nil {
		return Result{}, err
	}
	l, err := newLocal(r, in, out, diagnostic)
	if err != nil {
		return Result{}, err
	}
	defer l.close()
	// The order to start is on its way while the files still are, and waits there.
	messages := wire.New(stream)
	go l.send(messages, told{})
	go l.receive(messages)
	withdraw := o
	withdraw.Kind = withdrawStream
	stop := context.AfterFunc(ctx, func() {
		l.interrupt(ctx)
		if stream, err := streams.Open(); err == nil {
			_ = errors.Join(writeOpening(stream, withdraw), stream.Close())
		}
	})
	defer stop()
	prepared := r.prepared
	r.prepared = nil
	finished := progress.Begin(ctx, "Sending source to "+r.project.Host)
	result := Result{}
	result.Sent, err = prepared.run(ctx, streams, o)
	finished()
	if err != nil {
		l.signal("TERM")
	}
	l.wait(ctx)
	l.mu.Lock()
	refused, ended, started := l.refused, l.ended, l.started
	result.Lost, result.OutputFailure = l.lost, l.failure
	l.mu.Unlock()
	if started != nil {
		result.Started, result.Left = true, started.Left
	}
	if ended != nil {
		result.Code = ended.Code
	}
	if refused != nil {
		l.order(func() { l.received = true })
	}
	switch {
	case started != nil && ended != nil:
		// It can have started just before the exchange was stopped here.
	case started == nil && err != nil:
		return result, err
	case started == nil && ctx.Err() != nil && (refused != nil || streams.Err() == nil):
		return result, context.Cause(ctx)
	case refused != nil:
		return result, r.refusal(refused)
	default:
		return result, ErrUnknown
	}
	// What the command changed comes back whatever its exit code is, and also
	// when Ctrl-C stopped it.
	rest, release := signal.NotifyContext(context.WithoutCancel(ctx), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer release()
	last, err := r.project.prepare(rest, r.command)
	if err != nil {
		return result, err
	}
	o.Exchange, o.New = 2, false
	if result.Received, err = last.run(rest, streams, o); err != nil {
		return result, err
	}
	l.order(func() { l.received = true })
	if ended.Failure != nil {
		return result, ended.Failure.error()
	}
	return result, nil
}

// refusal explains why the command did not start.
func (r *Run) refusal(refused *refusal) error {
	if refused.Failure != nil {
		return refused.Failure.error()
	}
	checks := []doctor.Check{}
	if err := json.Unmarshal(refused.Checks, &checks); err != nil {
		return err
	}
	for i := range checks {
		for j, source := range checks[i].Sources {
			if source.Kind == remoteSource && r.command.Source != nil {
				checks[i].Sources[j] = r.command.Source(source.Path)
			}
		}
	}
	return &RequirementsError{Checks: checks}
}

// RequirementsError reports tools that the host does not have.
type RequirementsError struct{ Checks []doctor.Check }

func (e *RequirementsError) Error() string { return "the host does not have what the command requires" }

// local is this side of a running command.
type local struct {
	run     *Run
	console *console

	mu      sync.Mutex
	changed *sync.Cond
	// waiting is output that is not written yet, and written the offset after
	// what is.
	waiting []piece
	written int64
	lost    int64
	// input was read here. Its first byte has the offset taken.
	input      []byte
	taken      int64
	inputEnded bool
	signals    []string
	closed     []uint8
	answers    []valuesAnswer
	size       terminal.Size
	suspended  int
	resumed    int
	started    *started
	refused    *refusal
	ended      *ended
	// received tells the other side that nothing is needed there any more.
	received bool
	// gone is set when the connection ended, and over when this side is done.
	gone, over bool
	// failure is the first error of an output.
	failure error
	// sent is closed when no more orders are sent.
	sent chan struct{}
}

func newLocal(r *Run, in io.Reader, out, diagnostic io.Writer) (*local, error) {
	l := &local{run: r, sent: make(chan struct{})}
	l.changed = sync.NewCond(&l.mu)
	var err error
	l.console, err = openConsole(in, out, diagnostic)
	if err != nil {
		return nil, err
	}
	l.console.describe(&r.start)
	l.size = r.start.Size
	l.console.hide()
	return l, nil
}

func (l *local) order(update func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	update()
	l.changed.Broadcast()
}

func (l *local) signal(name string) { l.order(func() { l.signals = append(l.signals, name) }) }

// interrupt passes the signal on that ended the context.
func (l *local) interrupt(ctx context.Context) {
	name := "TERM"
	var cause process.SignalError
	if errors.As(context.Cause(ctx), &cause) {
		for known, number := range signals {
			if number == cause.Signal {
				name = known
			}
		}
	}
	l.signal(name)
}

// told is what the other side of a connection knows.
type told struct {
	started    bool
	input      int64
	inputEnded bool
	signals    int
	closed     int
	answers    int
	size       terminal.Size
	resumed    int
	seen       int64
	received   bool
}

// seenStep is how much output arrives before the other side is told.
const seenStep = 1 << 20

// send passes on what changed here.
func (l *local) send(s *wire.Stream, known told) {
	defer close(l.sent)
	l.mu.Lock()
	defer l.mu.Unlock()
	for !l.gone && !known.received {
		list := l.news(&known)
		if len(list) == 0 {
			if l.over {
				return
			}
			l.changed.Wait()
			continue
		}
		l.mu.Unlock()
		var err error
		for _, o := range list {
			err = errors.Join(err, s.Send(o))
		}
		err = errors.Join(err, s.Flush())
		l.mu.Lock()
		if err != nil {
			return
		}
	}
}

func (l *local) news(known *told) []order {
	list := []order{}
	if !known.started {
		known.started = true
		list = append(list, order{Start: &l.run.start})
		known.size = l.run.start.Size
	}
	if from := known.input - l.taken; from < int64(len(l.input)) {
		for rest := l.input[from:]; len(rest) > 0; {
			n := min(len(rest), pieceSize)
			list = append(list, order{Input: &piece{At: known.input, Data: rest[:n]}})
			known.input, rest = known.input+int64(n), rest[n:]
		}
	}
	if l.inputEnded && !known.inputEnded {
		known.inputEnded = true
		list = append(list, order{InputEnd: true})
	}
	for ; known.signals < len(l.signals); known.signals++ {
		list = append(list, order{Signal: l.signals[known.signals]})
	}
	for ; known.closed < len(l.closed); known.closed++ {
		list = append(list, order{Closed: []uint8{l.closed[known.closed]}})
	}
	for ; known.answers < len(l.answers); known.answers++ {
		list = append(list, order{Values: &l.answers[known.answers]})
	}
	if l.size != known.size {
		known.size = l.size
		size := l.size
		list = append(list, order{Size: &size})
	}
	if l.resumed > known.resumed {
		known.resumed = l.resumed
		list = append(list, order{Resume: true})
	}
	if l.written-known.seen >= seenStep {
		known.seen = l.written
		list = append(list, order{Seen: l.written})
	}
	if l.received {
		known.received = true
		list = append(list, order{Received: true})
	}
	return list
}

// receive follows the process there until the connection ends.
func (l *local) receive(s *wire.Stream) {
	for {
		var r report
		if err := s.Receive(&r); err != nil {
			break
		}
		l.order(func() { l.take(r) })
	}
	l.order(func() { l.gone = true })
}

func (l *local) take(r report) {
	switch {
	case r.Started != nil:
		l.started = r.Started
	case r.Output != nil:
		l.waiting = append(l.waiting, *r.Output)
	case r.Lost > 0:
		l.lost += r.Lost
	case r.Taken > 0:
		if n := r.Taken - l.taken; n > 0 && n <= int64(len(l.input)) {
			l.input, l.taken = l.input[n:], r.Taken
		}
	case r.Suspended > 0:
		l.suspended = r.Suspended
	case r.Values != nil:
		go l.answer(*r.Values)
	}
	// The last report can have both.
	if r.Refused != nil {
		l.refused = r.Refused
	}
	if r.Ended != nil {
		l.ended = r.Ended
	}
}

// answer reads values for a "dvt run" that the command started.
func (l *local) answer(request valuesRequest) {
	reply := valuesAnswer{ID: request.ID}
	snapshot, failure := l.values(request.ValuesRequest)
	if failure != nil {
		// What to do about it is done here.
		failure.Details, _ = protocol.ScopeGuidance(failure.Details, protocol.InvocationContext{IsolatedRoot: l.run.command.IsolatedRoot, Profile: request.Profile, ProfileKnown: true}).(map[string]any)
		reply.Failure = failureOf(failure)
	} else {
		portable := snapshot.Portable()
		snapshot.Destroy()
		portable.Profile = request.Profile
		reply.Snapshot = &portable
	}
	l.order(func() { l.answers = append(l.answers, reply) })
}

func (l *local) values(request ValuesRequest) (*values.Snapshot, *protocol.Error) {
	c := l.run.command
	if c.Answer == nil {
		return nil, protocol.NewError("remote_values_refused", "This command gets no values from the computer that started it.", 3, nil)
	}
	profile, failure := c.ProfileOf(request.Profile)
	if failure != nil {
		return nil, failure
	}
	if profile != c.Profile {
		return nil, protocol.NewError("remote_values_refused", "A command on another computer only gets values of its own project.", 3, map[string]any{"profile": request.Profile})
	}
	request.Profile = profile
	return c.Answer(context.Background(), request)
}

// wait makes the command look like a local one until it ends.
func (l *local) wait(ctx context.Context) {
	l.mu.Lock()
	for l.started == nil && !l.finished() {
		l.changed.Wait()
	}
	running := l.started != nil
	l.mu.Unlock()
	if !running {
		return
	}
	defer progress.Suspend(ctx)()
	done := make(chan struct{})
	l.console.attach(l, done)
	writing := sync.WaitGroup{}
	writing.Go(l.write)
	l.mu.Lock()
	for !l.finished() {
		if l.suspended > l.resumed && len(l.waiting) == 0 {
			number := l.suspended
			l.mu.Unlock()
			l.console.pause()
			l.mu.Lock()
			l.resumed, l.size = number, l.console.size()
			l.changed.Broadcast()
			continue
		}
		l.changed.Wait()
	}
	l.mu.Unlock()
	writing.Wait()
	close(done)
	l.console.detach()
}

// finished reports that nothing more comes from the command.
func (l *local) finished() bool { return l.gone || l.refused != nil || l.ended != nil }

// write shows the output of the command.
func (l *local) write() {
	l.mu.Lock()
	defer l.mu.Unlock()
	failed := [3]bool{}
	for {
		for len(l.waiting) == 0 {
			if l.finished() {
				return
			}
			l.changed.Wait()
		}
		next := l.waiting[0]
		l.mu.Unlock()
		var err error
		if target := l.console.target(next.To); target != nil && !failed[next.To] {
			_, err = target.Write(next.Data)
		}
		l.mu.Lock()
		l.waiting = l.waiting[1:]
		l.written = next.At + int64(len(next.Data))
		if err != nil {
			// A command here would get this error from its next write.
			failed[next.To] = true
			if l.failure == nil && !errors.Is(err, syscall.EPIPE) {
				l.failure = err
			}
			l.closed = append(l.closed, next.To)
		}
		l.changed.Broadcast()
	}
}

// close ends this side after the last orders were sent.
func (l *local) close() {
	l.order(func() { l.over = true })
	select {
	case <-l.sent:
	case <-time.After(closeWait):
		// Nothing gets through any more.
	}
	l.console.close()
}

const closeWait = 2 * time.Second

// inputLimit is how much input is read ahead of the command.
const inputLimit = 256 << 10

// room waits until more input is wanted. It reports false after the command.
func (l *local) room() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.input) >= inputLimit && !l.finished() {
		l.changed.Wait()
	}
	return !l.finished()
}

func (l *local) typed(data []byte, ended bool) {
	l.order(func() {
		l.input = append(l.input, data...)
		l.inputEnded = l.inputEnded || ended
	})
}
