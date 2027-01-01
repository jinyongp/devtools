package remoterun

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jinyongp/devtools/internal/mux"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/wire"
)

// Execute sends the folder, runs the command, and gets back what it changed. The
// command sees the given streams as a local one would. It goes on when the
// connection breaks, and Execute connects again.
func (r *Run) Execute(ctx context.Context, connection Connection, in io.Reader, out, diagnostic io.Writer) (Result, error) {
	id := make([]byte, 16)
	// Read never fails.
	_, _ = rand.Read(id)
	o := opening{Kind: runStream, Folder: r.folder, Exchange: 1, Run: hex.EncodeToString(id), New: true, Received: r.project.received()}
	waiting, err := r.project.remember(ctx, o.Run, r.command)
	if err != nil {
		connection.Close()
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return Result{}, err
	}
	l, err := newLocal(r, waiting, o.Run, in, out, diagnostic)
	if err != nil {
		connection.Close()
		waiting.forget()
		return Result{}, err
	}
	defer l.close()
	// The order to start is on its way while the files still are, and waits there.
	if err := l.join(connection, o); err != nil {
		waiting.forget()
		return Result{}, fmt.Errorf("%w: %w", ErrNeverStarted, err)
	}
	withdraw := o
	withdraw.Kind = withdrawStream
	first := l.link.streams
	stop := context.AfterFunc(ctx, func() {
		l.interrupt(ctx)
		if stream, err := first.Open(); err == nil {
			_ = errors.Join(writeOpening(stream, withdraw), stream.Close())
		}
	})
	defer stop()
	prepared := r.prepared
	r.prepared = nil
	finished := progress.Begin(ctx, "Sending files to "+r.project.Host)
	result := Result{ID: o.Run}
	result.Sent, err = prepared.run(ctx, first, o)
	l.sent = result.Sent
	finished()
	if err != nil && first.Err() != nil {
		err = fmt.Errorf("%w: %w", ErrNeverStarted, err)
	}
	switch {
	case err == nil:
		l.told()
	case !prepared.last.Load():
		// The host cannot start it without the files.
		waiting.forget()
		return result, err
	}
	// After an error, the host can still have everything. Then the command started
	// and goes on. The exchange after it settles what is missing here.
	return l.finish(ctx, result, err)
}

// Attach shows the rest of the output of an earlier command and gets its result.
// A command that still runs gets input and signals from here again.
func (p Project) Attach(ctx context.Context, connection Connection, e Earlier, c Command, in io.Reader, out, diagnostic io.Writer) (Result, error) {
	l, err := p.again(ctx, connection, e, c, in, out, diagnostic)
	if err != nil {
		return Result{ID: e.ID}, err
	}
	defer l.close()
	stop := context.AfterFunc(ctx, func() { l.interrupt(ctx) })
	defer stop()
	return l.finish(ctx, Result{ID: e.ID}, nil)
}

// Collected is what is known about an earlier command.
type Collected struct {
	// Exists is set unless the command never started, or its result arrived.
	Exists bool
	// Running is set when there is no result yet.
	Running bool
	// Unknown is set when the host does not know how the command ended.
	Unknown bool
	Code    int
	// Received is what it changed.
	Received Exchanged
}

// Collect gets the result of an earlier command without its output. It leaves a
// command alone that still runs.
func (p Project) Collect(ctx context.Context, connection Connection, e Earlier) (Collected, error) {
	l, err := p.again(ctx, connection, e, Command{}, nil, nil, nil)
	if errors.Is(err, ErrAttended) || errors.Is(err, ErrNoCommand) {
		return Collected{}, nil
	}
	if err != nil {
		return Collected{}, err
	}
	defer l.close()
	result, err := l.finish(ctx, Result{}, nil)
	c := Collected{Exists: result.Started, Code: result.Code, Received: result.Received}
	switch {
	case errors.Is(err, errRunning):
		c.Running, err = true, nil
	case errors.Is(err, ErrUnknown):
		c.Unknown, err = true, nil
	case errors.Is(err, ErrNeverStarted):
		err = nil
	}
	return c, err
}

// again connects to the process of an earlier command. Without streams, its
// output is left out.
func (p Project) again(ctx context.Context, connection Connection, e Earlier, c Command, in io.Reader, out, diagnostic io.Writer) (*local, error) {
	waiting, err := p.take(ctx, e.ID)
	if err != nil {
		connection.Close()
		return nil, err
	}
	c.Name, c.Inputs, c.Declared, c.Outputs = e.Name, e.Inputs, e.Declared, e.Outputs
	quiet := out == nil
	if quiet {
		out, diagnostic = io.Discard, io.Discard
	}
	l, err := newLocal(&Run{project: p, command: c, folder: p.copied()}, waiting, e.ID, in, out, diagnostic)
	if err != nil {
		connection.Close()
		waiting.release()
		return nil, err
	}
	l.earlier, l.quiet = true, quiet
	l.arrived = waiting.seen()
	if quiet {
		l.arrived = math.MaxInt64
	}
	l.written = l.arrived
	if err := l.join(connection, l.attach(p.received())); err != nil {
		l.close()
		return nil, err
	}
	return l, nil
}

// Stop ends a command and drops its result. Somebody who waits for it still gets
// that. It reports whether the command was running.
func (p Project) Stop(ctx context.Context, connection Connection, id string) (bool, error) {
	defer connection.Close()
	stream, err := mux.New(connection).Open()
	if err != nil {
		return false, err
	}
	defer context.AfterFunc(ctx, connection.Close)()
	if err := writeOpening(stream, opening{Kind: stopStream, Folder: p.copied(), Run: id}); err != nil {
		return false, err
	}
	var answer stopped
	if err := wire.New(stream).Receive(&answer); err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return false, err
	}
	if answer.Failure != nil {
		return false, answer.Failure.error()
	}
	if waiting, err := p.take(ctx, id); err == nil {
		waiting.forget()
	}
	return answer.Where == running, nil
}

// Inspect asks a host what a command in the folder would find there. Only the
// names and paths of the environment are sent.
func (p Project) Inspect(ctx context.Context, connection Connection, environment []string) (Inspection, error) {
	defer connection.Close()
	question := inspection{Roots: p.roots(Command{Environment: environment})}
	for _, v := range Variables(environment, question.Roots) {
		if v.Value = ""; len(v.Paths) > 0 {
			question.Environment = append(question.Environment, v)
		}
	}
	answer := Inspection{}
	stream, err := mux.New(connection).Open()
	if err != nil {
		return answer, err
	}
	defer context.AfterFunc(ctx, connection.Close)()
	s := wire.New(stream)
	err = writeOpening(stream, opening{Kind: inspectStream, Folder: p.copied()})
	if err == nil {
		err = errors.Join(s.Send(question), s.Flush())
	}
	if err == nil {
		err = s.Receive(&answer)
	}
	if err != nil && ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	if err == nil && answer.Failure != nil {
		err = answer.Failure.error()
	}
	return answer, err
}

// link is one connection to the process that holds the command.
type link struct {
	connection Connection
	streams    *mux.Connection
	// sent is closed when no more orders are sent, and ended when nothing more
	// arrives.
	sent, ended chan struct{}
	// repeated is set when this is not the first stream on the connection.
	repeated bool
}

// join starts to follow the process there on a new connection.
func (l *local) join(connection Connection, o opening) error {
	streams := mux.New(connection)
	if err := l.follow(&link{connection: connection, streams: streams}, o); err != nil {
		connection.Close()
		return err
	}
	streams.Beat(silence / 3)
	return nil
}

func (l *local) follow(k *link, o opening) error {
	stream, err := k.streams.Open()
	if err == nil {
		err = writeOpening(stream, o)
	}
	if err != nil {
		return err
	}
	k.sent, k.ended = make(chan struct{}), make(chan struct{})
	l.order(func() { l.link, l.gone, l.hello = k, false, nil })
	l.reported = append(l.reported, o.Received...)
	messages := wire.New(stream)
	go l.send(messages, k, told{attached: !o.New})
	go l.receive(messages, k)
	return nil
}

// leaveLink ends the connection.
func (l *local) leaveLink() {
	l.link.connection.Close()
	<-l.link.ended
	<-l.link.sent
}

func (l *local) attach(received []string) opening {
	return opening{Kind: runStream, Folder: l.run.folder, Run: l.id, Exchange: 1, Received: received}
}

// told drops the notes about commands that the host forgot. It did that before
// it answered.
func (l *local) told() {
	l.run.project.told(l.reported)
	l.reported = nil
}

const (
	// firstPause is between two attempts to connect. It gets longer up to
	// longestPause.
	firstPause   = 500 * time.Millisecond
	longestPause = 5 * time.Second
	// answerWait is how long a host may take to tell whether a command started
	// that is not wanted any more.
	answerWait = 5 * time.Second
)

var (
	errPatience = errors.New("the host was out of reach for too long")
	errRunning  = errors.New("the command still runs")
)

// again asks the host what is left of a command whose process there ended
// without a word, when the connection is fine.
func (l *local) again(ctx context.Context) bool {
	old := l.link
	if old.streams.Err() != nil || old.repeated {
		return false
	}
	<-old.ended
	<-old.sent
	next := &link{connection: old.connection, streams: old.streams, repeated: true}
	return l.follow(next, l.attach(nil)) == nil && l.greeted(ctx)
}

// rejoin connects again after the connection broke. Ctrl-C then only ends the
// waiting.
func (l *local) rejoin(ctx context.Context) error {
	p := l.run.project
	waiting, stop := impatient(ctx, p.Patience)
	defer stop()
	if l.again(waiting) {
		return nil
	}
	reason := l.link.streams.Err()
	l.leaveLink()
	if reason == nil {
		reason = io.ErrUnexpectedEOF
	}
	if p.Connect == nil || l.quiet {
		return &LostError{reason}
	}
	l.console.rest()
	notify := func(n Notice) {
		if p.Notify != nil {
			p.Notify(n)
		}
	}
	notify(ConnectionLost)
	for pause := time.Duration(0); ; pause = min(max(2*pause, firstPause), longestPause) {
		select {
		case <-waiting.Done():
		case <-time.After(pause):
		}
		var connection Connection
		if waiting.Err() == nil {
			if c, err := p.Connect(waiting); err != nil {
				reason = err
			} else {
				connection = c
			}
		}
		var unreachable *remote.UnreachableError
		switch {
		case waiting.Err() != nil:
			if connection != nil {
				connection.Close()
			}
			if errors.Is(context.Cause(waiting), errPatience) {
				return &LostError{reason}
			}
			return ErrDetached
		case connection == nil && !errors.As(reason, &unreachable):
			// Waiting does not help there.
			return &LostError{reason}
		case connection == nil || l.join(connection, l.attach(nil)) != nil:
			continue
		}
		if l.greeted(waiting) {
			notify(Reconnected)
			l.console.goOn()
			return nil
		}
		l.leaveLink()
	}
}

// impatient returns a context that ends with the next signal to stop, or after
// the patience. The time that a computer sleeps does not count.
func impatient(ctx context.Context, patience time.Duration) (context.Context, func()) {
	waiting, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	before := ctx.Done()
	if ctx.Err() != nil {
		// That one went to the command.
		before = nil
	}
	var late <-chan time.Time
	if patience > 0 {
		timer := time.NewTimer(patience)
		context.AfterFunc(waiting, func() { timer.Stop() })
		late = timer.C
	}
	go func() {
		select {
		case received := <-signals:
			cancel(process.SignalError{Signal: received.(syscall.Signal)})
		case <-before:
			cancel(context.Cause(ctx))
		case <-late:
			cancel(errPatience)
		case <-waiting.Done():
		}
	}()
	return waiting, func() {
		signal.Stop(signals)
		cancel(nil)
	}
}

// greeted waits until the process there answers on a new connection.
func (l *local) greeted(ctx context.Context) bool {
	defer context.AfterFunc(ctx, func() { l.order(func() {}) })()
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.hello == nil && !l.gone && ctx.Err() == nil {
		l.changed.Wait()
	}
	return l.hello != nil
}

// finish follows the command until it ended and gets what it changed. failed is
// the error of the exchange before it.
func (l *local) finish(ctx context.Context, result Result, failed error) (Result, error) {
	left := l.wait(ctx)
	l.mu.Lock()
	refused, ended, started, gone := l.refused, l.ended, l.started, l.missing
	result.Lost, result.OutputFailure = l.lost, l.failure
	l.mu.Unlock()
	if started != nil {
		result.Started, result.Left = true, started.Left
	}
	if ended != nil {
		result.Ended, result.Code = true, ended.Code
	}
	switch {
	case refused != nil || gone != nil && !gone.Started:
		// Nobody has to get anything.
		l.waiting.forget()
		l.order(func() { l.received = true })
		switch {
		case failed != nil:
			return result, failed
		case ctx.Err() != nil:
			return result, context.Cause(ctx)
		case refused != nil:
			return result, l.run.refusal(refused)
		}
		return result, ErrNeverStarted
	case ended == nil && gone == nil:
		return result, left
	}
	result.Started = true
	// What the command changed comes back whatever its exit code is, and also
	// when Ctrl-C stopped it.
	rest, release := signal.NotifyContext(context.WithoutCancel(ctx), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer release()
	if err := l.fetch(rest, &result); err != nil {
		if rest.Err() != nil {
			err = ErrDetached
		}
		return result, err
	}
	if err := l.waiting.arrived(); err != nil {
		return result, err
	}
	l.order(func() { l.received = true })
	switch {
	case ended == nil:
		return result, ErrUnknown
	case ended.Failure != nil:
		return result, ended.Failure.error()
	}
	return result, nil
}

// fetch gets what the command changed. A broken connection starts it over.
func (l *local) fetch(ctx context.Context, result *Result) error {
	for {
		t, err := l.run.project.prepare(ctx, l.run.command, result.Received.Files.Kept)
		if err != nil {
			return err
		}
		o := l.attach(nil)
		o.Exchange = 2
		moved, err := t.run(ctx, l.link.streams, o)
		result.Received.add(moved)
		if err == nil {
			l.told()
			return nil
		}
		if ctx.Err() != nil || l.link.streams.Err() == nil {
			return err
		}
		if err := l.rejoin(ctx); err != nil {
			return err
		}
	}
}
