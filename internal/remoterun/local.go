package remoterun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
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
	// Connect makes a new connection after one broke. Without it, nothing is
	// tried again.
	Connect func(context.Context) (Connection, error)
	// Patience is how long that is tried, 0 for as long as the user waits.
	Patience time.Duration
	// Notify tells what happens to the connection of a running command.
	Notify func(Notice)
}

// Notice is something that the user has to know at once.
type Notice int

const (
	// ConnectionLost comes before new attempts to connect.
	ConnectionLost Notice = iota + 1
	Reconnected
)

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
	// Hide learns secret values before they can be in the output: those that a
	// "dvt run" in the command gets, and all of them for an earlier command.
	Hide func(secrets []string) error
	// Started is called once the command runs, before its output. It gets what was
	// sent for it, which is nothing for an earlier command.
	Started func(Exchanged)
	// Note is kept here until the result arrived, for the process that gets it.
	// It must not have secrets.
	Note json.RawMessage
}

// Exchanged is what an exchange did.
type Exchanged struct {
	Files foldersync.Result
	Git   gitsync.Result
}

// add puts the results of an exchange that had to be repeated together. What the
// first one did can appear in the next one again.
func (e *Exchanged) add(next Exchanged) {
	f, g := &e.Files, &e.Git
	f.Sent, f.Received = f.Sent+next.Files.Sent, f.Received+next.Files.Received
	f.Outputs = joined(f.Outputs, next.Files.Outputs)
	f.Kept = append(f.Kept, next.Files.Kept...)
	f.Left = next.Files.Left
	g.MissingHere, g.MissingThere = next.Git.MissingHere, next.Git.MissingThere
	g.Updated, g.Saved = joined(g.Updated, next.Git.Updated), joined(g.Saved, next.Git.Saved)
	g.HeadKept, g.IndexKept = joined(g.HeadKept, next.Git.HeadKept), joined(g.IndexKept, next.Git.IndexKept)
	g.StayedThere, g.LeftThere, g.LeftHere = next.Git.StayedThere, next.Git.LeftThere, next.Git.LeftHere
}

func joined[T comparable](list, next []T) []T {
	for _, item := range next {
		if !slices.Contains(list, item) {
			list = append(list, item)
		}
	}
	return list
}

// Result is how a command ended.
type Result struct {
	// ID finds the command again while its result is not here.
	ID string
	// Started is set when the command ran, and Ended when it is over with the exit
	// code Code.
	Started, Ended bool
	Code           int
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

var (
	// ErrDetached reports that the user stopped to wait for a command. It goes on.
	ErrDetached = errors.New("devtools stopped waiting for the command")
	// ErrUnknown reports a command that the host does not hold any more, after a
	// restart for example. What it changed is here.
	ErrUnknown = errors.New("the host does not know how the command ended")
	// ErrNeverStarted reports a connection that broke before the command started.
	// It did not run and will not.
	ErrNeverStarted = errors.New("the connection was lost before the command started")
)

// LostError reports a connection that did not come back while a command ran, or
// could have started.
type LostError struct{ Reason error }

func (e *LostError) Error() string {
	return "the connection was lost and the result of the command is unknown: " + e.Reason.Error()
}

func (e *LostError) Unwrap() error { return e.Reason }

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
	roots := p.roots(c)
	r := &Run{project: p, command: c, folder: p.copied()}
	r.start = start{
		Name: c.Name, Arguments: c.Arguments, Directory: c.Directory, Environment: Variables(c.Environment, roots), Roots: roots,
		IsolatedRoot: c.IsolatedRoot, Values: c.Values, Outputs: c.Outputs, Requirements: requirements{Profile: c.Profile, Env: c.Env, Tools: c.Tools, Offset: c.Offset},
	}
	r.start.Umask = umask()
	var err error
	r.prepared, err = p.prepare(ctx, c, nil)
	return r, err
}

// copied names the copy of the folder.
func (p Project) copied() Folder {
	sum := sha256.Sum256([]byte(p.Folder))
	name := filepath.Base(p.Folder)
	if name == "/" {
		name = "root"
	}
	return Folder{ID: hex.EncodeToString(sum[:8]), Name: name}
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
		for directory := shown; filepath.IsAbs(directory) && filepath.Dir(directory) != directory; directory = filepath.Dir(directory) {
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

// prepare reads the folder. kept is what an exchange kept that is repeated.
func (p Project) prepare(ctx context.Context, c Command, kept []foldersync.Kept) (*transfer, error) {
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
	}.Prepare(ctx, foldersync.Request{Rules: rules, Inputs: c.Inputs, Declared: c.Declared, Outputs: c.Outputs, Kept: kept})
	t.hide()
	if err != nil {
		return nil, err
	}
	return t, nil
}

// complete reports whether all files were sent. Until then, the host cannot start
// a command.
func (t *transfer) complete() bool {
	select {
	case <-t.settled.ready:
		return t.settled.err == nil
	default:
		return false
	}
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
	id      string
	console *console
	// waiting is the note here that the result did not arrive yet.
	waiting *slot
	// sent is the exchange before the command.
	sent Exchanged
	// earlier is set for a command that another process started, and quiet when
	// only its result is wanted.
	earlier, quiet bool
	// reported are earlier commands that the host can forget.
	reported []string
	// link is the current connection. Only the goroutine that waits for the
	// command replaces it.
	link *link

	mu      sync.Mutex
	changed *sync.Cond
	// hello is the greeting on the current connection.
	hello *hello
	// unwritten is output that is not written yet. written is the offset after
	// what is, and arrived the one after all of it.
	unwritten        []piece
	written, arrived int64
	lost             int64
	// input was read here. Its first byte has the offset taken.
	input      []byte
	taken      int64
	inputEnded bool
	signals    []string
	// signaled is how many signals the command got from an earlier process.
	signaled  int
	closed    []uint8
	answers   []valuesAnswer
	size      terminal.Size
	suspended int
	resumed   int
	started   *started
	refused   *refusal
	ended     *outcome
	missing   *gone
	// left tells why this side does not wait any more for a command that can
	// still run.
	left error
	// received tells the other side that nothing is needed there any more.
	received bool
	// gone is set when the connection ended, and over when this side is done.
	gone, over bool
	// failure is the first error of an output.
	failure error
}

func newLocal(r *Run, waiting *slot, id string, in io.Reader, out, diagnostic io.Writer) (*local, error) {
	l := &local{run: r, id: id, waiting: waiting}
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
	// attached is set for a command that started on an earlier connection.
	attached bool
	// started is set after the order to start it, or to attach to it.
	started    bool
	greeted    bool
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
func (l *local) send(s *wire.Stream, k *link, known told) {
	defer close(k.sent)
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
	switch {
	case known.started:
	case known.attached:
		list = append(list, order{Attach: &attach{Seen: l.arrived}})
		known.seen = l.arrived
	default:
		list = append(list, order{Start: &l.run.start})
		known.size = l.run.start.Size
	}
	known.started = true
	if known.attached && !known.greeted {
		if l.hello == nil {
			return list
		}
		// The rest depends on what arrived there.
		known.greeted = true
		if l.earlier && l.taken < l.hello.Received && len(l.input) == 0 {
			l.taken = l.hello.Received
		}
		known.input, known.signals, known.answers = max(l.taken, l.hello.Received), max(0, l.hello.Signals-l.signaled), len(l.answers)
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
		list = append(list, order{Resume: l.resumed})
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
func (l *local) receive(s *wire.Stream, k *link) {
	defer close(k.ended)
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
	case r.Hello != nil:
		if l.hello = r.Hello; l.earlier && l.started == nil {
			// The signals before belong to the process that started it.
			l.signaled = r.Hello.Signals
			if hide := l.run.command.Hide; hide != nil {
				if err := hide(r.Hello.Secrets); err != nil {
					l.left = err
				}
			}
		}
	case r.Gone != nil:
		l.missing = r.Gone
	case r.Started != nil:
		if l.started == nil {
			l.started = r.Started
		}
	case r.Output != nil:
		l.unwritten = append(l.unwritten, *r.Output)
		l.arrived = r.Output.At + int64(len(r.Output.Data))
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
		if hide := l.run.command.Hide; hide != nil {
			if err := hide(reply.secrets()); err != nil {
				reply.Snapshot = nil
				reply.Failure = failureOf(protocol.NewError("redaction_unavailable", "The output could not be protected with these values: "+err.Error()+".", 3, nil))
			}
		}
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

// wait makes the command look like a local one until it ends. It returns an error
// when the command can still run.
func (l *local) wait(ctx context.Context) error {
	// A host that does not tell in time whether the command started is not waited
	// for when nobody wants it any more.
	defer context.AfterFunc(ctx, func() {
		time.AfterFunc(answerWait, func() {
			l.order(func() {
				if l.started == nil && l.left == nil {
					l.left = ErrDetached
				}
			})
		})
	})()
	hide := func() {}
	shown := l.quiet
	l.mu.Lock()
	// The start, the output and the end can arrive together.
	for !l.finished() || l.started != nil && !shown {
		var err error
		switch {
		case l.started != nil && !shown:
			shown = true
			l.mu.Unlock()
			hide = l.show(ctx)
			l.mu.Lock()
		case l.quiet && l.hello != nil && l.hello.Running && l.started != nil:
			l.left = errRunning
		case l.gone && l.started == nil && ctx.Err() != nil:
			l.left = ErrDetached
		case l.gone:
			l.mu.Unlock()
			err = l.rejoin(ctx)
			l.mu.Lock()
			if err != nil {
				l.left = err
			}
		case l.suspended > l.resumed && len(l.unwritten) == 0:
			number := l.suspended
			l.mu.Unlock()
			streams := l.link.streams
			streams.Rest()
			l.console.pause()
			streams.Wake()
			l.mu.Lock()
			l.resumed, l.size = number, l.console.size()
			l.changed.Broadcast()
		default:
			l.changed.Wait()
		}
	}
	l.changed.Broadcast()
	left := l.left
	l.mu.Unlock()
	hide()
	return left
}

// show hands the terminal to the command. The returned function takes it back
// after the output.
func (l *local) show(ctx context.Context) func() {
	if started := l.run.command.Started; started != nil {
		started(l.sent)
	}
	resume := progress.Suspend(ctx)
	done := make(chan struct{})
	if l.earlier {
		l.console.adapt(l.hello)
	}
	l.console.attach(l, done)
	writing := sync.WaitGroup{}
	writing.Go(l.write)
	return func() {
		writing.Wait()
		close(done)
		l.console.detach()
		resume()
	}
}

// finished reports that nothing more comes from the command.
func (l *local) finished() bool {
	return l.refused != nil || l.ended != nil || l.missing != nil || l.left != nil
}

// write shows the output of the command.
func (l *local) write() {
	l.mu.Lock()
	defer l.mu.Unlock()
	failed := [3]bool{}
	for {
		for len(l.unwritten) == 0 {
			if l.finished() {
				return
			}
			l.changed.Wait()
		}
		next := l.unwritten[0]
		l.mu.Unlock()
		var err error
		if target := l.console.target(next.To); target != nil && !failed[next.To] {
			_, err = target.Write(next.Data)
		}
		l.mu.Lock()
		l.unwritten = l.unwritten[1:]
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
	if l.link != nil {
		select {
		case <-l.link.sent:
		case <-time.After(closeWait):
			// Nothing gets through any more.
		}
		l.link.connection.Close()
	}
	l.console.close()
	if !l.quiet {
		l.waiting.leave(l.written)
	}
	l.waiting.release()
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

// pass reads input that is not a file.
func (l *local) pass(in io.Reader) {
	buffer := make([]byte, pieceSize)
	for l.room() {
		n, err := 0, io.EOF
		if in != nil {
			n, err = in.Read(buffer)
		}
		l.typed(buffer[:n], err != nil)
		if err != nil {
			return
		}
	}
}

func (l *local) typed(data []byte, ended bool) {
	l.order(func() {
		l.input = append(l.input, data...)
		l.inputEnded = l.inputEnded || ended
	})
}
