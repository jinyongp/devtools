package remoterun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/gitsync"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/mux"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/wire"
)

// home is the directory of devtools on a host. It has these parts:
//
//	bin   the builds that were sent
//	data  what "dvt run" in a command keeps
//	work  the copies of folders
//	runs  the commands that run, or whose result nobody has yet
//	spare room for the exchanges after a command that fills the disk
type home string

// currentHome finds it from the program, which is bin/BUILD/devtools.
func currentHome() (home, string, error) {
	program, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	return home(filepath.Dir(filepath.Dir(filepath.Dir(program)))), program, nil
}

var (
	folderID = regexp.MustCompile(`^[0-9a-f]{16}$`)
	runID    = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

func (f Folder) check() error {
	if !folderID.MatchString(f.ID) || !filepath.IsLocal(f.Name) || f.Name == "." || strings.ContainsAny(f.Name, `/\`) {
		return errors.New("the folder is invalid")
	}
	return nil
}

func (h home) data() string             { return filepath.Join(string(h), "data") }
func (h home) runs() string             { return filepath.Join(string(h), "runs") }
func (h home) run(id string) string     { return filepath.Join(h.runs(), id) }
func (h home) work(id string) string    { return filepath.Join(string(h), "work", id) }
func (h home) used(id string) string    { return filepath.Join(h.work(id), "used") }
func (h home) running(id string) string { return filepath.Join(h.work(id), "running") }

// workID names the copy of a folder from one sender.
func workID(sender string, folder Folder) string { return sender + "-" + folder.ID }

// host serves one connection.
type host struct {
	// ctx is the one of the connection. An exchange goes on when the command
	// that it is for fails.
	ctx        context.Context
	home       home
	program    string
	sender     string
	connection *mux.Connection

	mu        sync.Mutex
	exchanges map[int]*exchange
}

// Main runs the part of devtools for hosts.
func Main(ctx context.Context, arguments []string, version, commit string, in io.Reader, out io.Writer) error {
	if len(arguments) == 1 && arguments[0] == "hold" {
		return hold(ctx)
	}
	if len(arguments) == 1 && arguments[0] == "look" {
		return around(ctx, out)
	}
	return remote.Program{Version: version, Commit: commit, Serve: serve}.Main(ctx, arguments, in, out)
}

func serve(ctx context.Context, sender string, connection io.ReadWriter) error {
	place, program, err := currentHome()
	if err != nil {
		return err
	}
	h := &host{ctx: ctx, home: place, program: program, sender: sender, connection: mux.New(connection), exchanges: map[int]*exchange{}}
	h.connection.Watch(silence)
	// What is being put in place gets done even when the connection breaks.
	work := sync.WaitGroup{}
	h.home.useSpare()
	defer h.home.keepSpare()
	defer work.Wait()
	work.Go(func() { h.home.tidy(ctx) })
	for {
		stream, err := h.connection.Accept()
		if err != nil {
			// The other side closes the connection when it has everything.
			return nil
		}
		o, err := readOpening(stream)
		if err == nil {
			err = o.check()
		}
		if err != nil {
			return err
		}
		if len(o.Received) > 0 {
			work.Go(func() { h.forget(o.Received) })
		}
		var serve func()
		switch o.Kind {
		case filesStream:
			serve = func() { h.exchange(o).serveFiles(ctx, stream) }
		case gitStream:
			serve = func() { h.exchange(o).serveGit(stream) }
		case runStream:
			// The directory tells the exchange that there will be a process.
			made := false
			if o.New {
				made, err = h.home.create(o.Run)
			}
			serve = func() {
				switch {
				case err != nil:
					refuse(stream, err)
				case made:
					h.serveRun(ctx, o, stream)
				default:
					h.serveAgain(ctx, o, stream)
				}
			}
		case stopStream:
			serve = func() {
				where, err := h.stop(o.Run)
				s := wire.New(stream)
				_ = errors.Join(s.Send(stopped{Where: where, Failure: failureOf(unheld(err))}), s.Flush())
			}
		case withdrawStream:
			serve = func() { h.exchange(o).begin.set(struct{}{}, errWithdrawn) }
		case inspectStream:
			serve = func() { h.inspect(stream) }
		default:
			return errors.New("the stream is unknown")
		}
		work.Go(func() {
			defer stream.Close()
			serve()
		})
	}
}

func (o opening) check() error {
	if o.Run != "" && !runID.MatchString(o.Run) {
		return errors.New("the command is invalid")
	}
	return o.Folder.check()
}

// create makes the directory of a command. It reports false for a command that
// is known already.
func (h home) create(run string) (bool, error) {
	if err := os.MkdirAll(h.runs(), 0700); err != nil {
		return false, err
	}
	err := os.Mkdir(h.run(run), 0700)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	return err == nil, err
}

// exchange is one exchange of the files and the Git state.
type exchange struct {
	files foldersync.Remote
	git   *gitsync.Service
	// settled has the files once they are in place.
	settled result[foldersync.Files]
	// filesDone and gitDone are set when each part ended.
	filesDone, gitDone result[struct{}]
	// begin decides once whether the command starts.
	begin result[struct{}]
}

var errWithdrawn = errors.New("the command is not wanted any more")

// result is set once by one goroutine and read by others.
type result[T any] struct {
	once  sync.Once
	ready chan struct{}
	value T
	err   error
}

func newResult[T any]() result[T] { return result[T]{ready: make(chan struct{})} }

func (r *result[T]) set(value T, err error) {
	r.once.Do(func() {
		r.value, r.err = value, err
		close(r.ready)
	})
}

func (r *result[T]) wait(ctx context.Context) (T, error) {
	select {
	case <-r.ready:
		return r.value, r.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

// exchange returns the exchange that a stream belongs to. Its streams can arrive
// in any order.
func (h *host) exchange(o opening) *exchange {
	h.mu.Lock()
	defer h.mu.Unlock()
	if x := h.exchanges[o.Exchange]; x != nil {
		return x
	}
	x := &exchange{settled: newResult[foldersync.Files](), filesDone: newResult[struct{}](), gitDone: newResult[struct{}](), begin: newResult[struct{}]()}
	h.exchanges[o.Exchange] = x
	h.home.useSpare()
	id := workID(h.sender, o.Folder)
	files := foldersync.Remote{Directory: h.home.work(id), Name: o.Folder.Name}
	x.git = gitsync.Remote{
		Directory: files.Directory, Folder: files.Folder(), Settled: x.settled.wait,
		Idle: func() bool { return free(h.ctx, h.home.running(id)) },
		Path: func() string { return h.home.searchPath(o.Run) },
	}.Begin(h.ctx)
	files.Tracked, files.Open = x.git.Tracked, x.git.Open
	files.Settled = func(f foldersync.Files) { x.settled.set(f, nil) }
	if known, err := readRecord(h.home.run(o.Run)); err == nil {
		files.Started = known.Outputs
	}
	x.files = files
	return x
}

// free reports whether nobody holds a lock.
func free(ctx context.Context, path string) bool {
	release, ok, err := maintenance.TryLockExclusive(ctx, path)
	if err != nil || !ok {
		return false
	}
	release()
	return true
}

func (x *exchange) serveFiles(ctx context.Context, stream io.ReadWriter) {
	release, err := use(ctx, filepath.Join(x.files.Directory, "used"))
	if err == nil {
		defer release()
		err = x.files.Serve(ctx, stream)
	}
	x.settled.set(foldersync.Files{}, errors.Join(err, errors.New("the files were not exchanged")))
	x.filesDone.set(struct{}{}, err)
}

func (x *exchange) serveGit(stream io.ReadWriter) { x.gitDone.set(struct{}{}, x.git.Serve(stream)) }

// wait returns when both parts are done, or the other side is gone.
func (x *exchange) wait(gone <-chan struct{}) error {
	for _, part := range []*result[struct{}]{&x.filesDone, &x.gitDone} {
		select {
		case <-part.ready:
			if part.err != nil {
				return part.err
			}
		case <-gone:
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

// use keeps the copy of a folder while it is in use and notes the time.
func use(ctx context.Context, lock string) (func(), error) {
	release, err := maintenance.LockShared(ctx, lock)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	_ = os.Chtimes(lock, now, now)
	return release, nil
}

// decide reports an error when the command must not start. It only starts in a
// folder that is complete, and for somebody who is still there and wants it. The
// last call, which is ready to start it, settles that.
func (h *host) decide(ctx context.Context, o opening, ready bool) error {
	x := h.exchange(o)
	err := x.wait(h.connection.Done())
	if err == nil {
		err = h.connection.Err()
	}
	if err != nil || ready {
		x.begin.set(struct{}{}, err)
	}
	_, err = x.begin.wait(ctx)
	return err
}

// serveRun starts a command and connects the other side with the process that
// holds it.
func (h *host) serveRun(ctx context.Context, o opening, stream *mux.Stream) {
	launching, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		if h.decide(launching, o, false) != nil {
			cancel()
		}
	}()
	connection, err := h.launch(launching, o.Run)
	var greeting []byte
	if err == nil {
		defer connection.Close()
		greeting, err = h.greet(connection, o)
	}
	switch {
	case launching.Err() != nil:
		h.tell(o.Run, stream, absent, record{})
		return
	case err != nil:
		refuse(stream, err)
		return
	}
	h.join(ctx, stream, connection, greeting, func() {
		// Without the order to start, the process tells so and ends.
		if h.decide(ctx, o, true) != nil {
			h.home.withdraw(o.Run)
			_, _ = io.Copy(io.Discard, stream)
		}
	})
}

// serveAgain connects the other side with a command that started earlier, or
// tells what is left of it.
func (h *host) serveAgain(ctx context.Context, o opening, stream *mux.Stream) {
	for deadline := time.Now().Add(reachWait); ; time.Sleep(5 * time.Millisecond) {
		connection, where, known, err := h.reach(ctx, o.Run)
		switch {
		case err != nil:
			refuse(stream, err)
			return
		case connection == nil:
			h.tell(o.Run, stream, where, known)
			return
		}
		defer connection.Close()
		greeting, err := h.greet(connection, o)
		if err == nil {
			h.join(ctx, stream, connection, greeting, func() {})
			return
		}
		// The process ended just now, and another look finds what it left.
		if time.Now().After(deadline) || ctx.Err() != nil {
			refuse(stream, err)
			return
		}
	}
}

// greet tells the process who is there and reads the start of its answer, which
// it gives at once.
func (h *host) greet(connection net.Conn, o opening) ([]byte, error) {
	o.Folder.ID = workID(h.sender, o.Folder)
	if err := writeOpening(connection, o); err != nil {
		return nil, err
	}
	greeting := make([]byte, 4<<10)
	n, err := connection.Read(greeting)
	if n > 0 {
		err = nil
	}
	return greeting[:n], err
}

// join passes everything on between the other side and the process, after before.
func (h *host) join(ctx context.Context, stream *mux.Stream, connection net.Conn, greeting []byte, before func()) {
	defer context.AfterFunc(ctx, func() { _ = connection.Close() })()
	go func() {
		before()
		_, _ = io.Copy(connection, stream)
		_ = connection.Close()
	}()
	if _, err := stream.Write(greeting); err == nil {
		_, _ = io.Copy(stream, connection)
	}
}

func refuse(stream io.ReadWriter, err error) {
	s := wire.New(stream)
	_ = errors.Join(s.Send(report{Hello: &hello{Version: messageVersion}, Refused: &refusal{Failure: failureOf(unheld(err))}}), s.Flush())
}

// tell answers for a command that no process holds any more.
func (h *host) tell(run string, stream io.ReadWriter, where standing, known record) {
	s := wire.New(stream)
	var o order
	if s.Receive(&o) != nil {
		return
	}
	list := []report{{Hello: &hello{Version: messageVersion}}}
	if where == ended {
		list = append(list, report{Started: &started{}})
		if o.Attach != nil && o.Attach.Seen < known.Output {
			list = append(list, report{Lost: known.Output - o.Attach.Seen})
		}
		list = append(list, report{Ended: &outcome{Code: known.Exit}})
	} else {
		list = append(list, report{Gone: &gone{Started: where == unknown}})
	}
	for _, r := range list {
		if s.Send(r) != nil {
			return
		}
	}
	for s.Flush() == nil {
		o = order{}
		if s.Receive(&o) != nil {
			return
		}
		if o.Received {
			_ = os.RemoveAll(h.home.run(run))
		}
	}
}

// startWait is enough for the slowest profile of a login shell.
const startWait = 60 * time.Second

// The process that holds a command gets these from the login shell, so that no
// shell has to quote them.
const (
	programVariable = "DEVTOOLS_REMOTE_PROGRAM"
	holdVariable    = "DEVTOOLS_REMOTE_HOLD"
)

// loginArguments make a shell read the profile of the user. The "-" before the
// name does that, but bash only follows it in some builds without a terminal.
// That includes sh of macOS. Not every other shell knows the option.
func loginArguments(shell string) []string {
	name := filepath.Base(shell)
	arguments := []string{"-" + name}
	if resolved, err := filepath.EvalSymlinks(shell); err == nil {
		name = filepath.Base(resolved)
	}
	if name == "bash" || name == "sh" && runtime.GOOS == "darwin" {
		arguments = append(arguments, "-l")
	}
	return arguments
}

// launch starts the process that holds a new command. It is a login shell
// first, because that is where the user's tools get on the search path.
func (h *host) launch(ctx context.Context, run string) (_ net.Conn, err error) {
	directory := h.home.run(run)
	defer func() {
		if err != nil {
			_ = os.RemoveAll(directory)
		}
	}()
	log, err := os.OpenFile(filepath.Join(directory, "log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	shell := loginShell()
	command := exec.Command(shell)
	command.Args = append(loginArguments(shell), "-c", `exec "$`+programVariable+`" __remote hold`)
	command.Env = append(os.Environ(), programVariable+"="+h.program, holdVariable+"="+run+" "+h.sender)
	command.Stderr = log
	if command.Dir, err = os.UserHomeDir(); err != nil {
		return nil, err
	}
	if err := process.StartDetached(command); err != nil {
		return nil, fmt.Errorf("the login shell does not start: %w", err)
	}
	ended := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(ended)
	}()
	for deadline := time.Now().Add(startWait); ; {
		if connection, err := dial(directory); err == nil {
			return connection, nil
		}
		select {
		case <-ended:
			return nil, errors.New("the login shell ended with " + command.ProcessState.String() + lastLine(log.Name()))
		case <-ctx.Done():
			endSession(command.Process)
			return nil, ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			endSession(command.Process)
			return nil, fmt.Errorf("the login shell did not finish within %v", startWait)
		}
	}
}

func lastLine(path string) string {
	text, err := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(text)), "\n")
	if err != nil || lines[len(lines)-1] == "" {
		return ""
	}
	return ": " + lines[len(lines)-1]
}

// searchPath asks the process that holds a command for the search path that its
// login gave.
func (h home) searchPath(run string) string {
	if !runID.MatchString(run) {
		return ""
	}
	for deadline := time.Now().Add(startWait); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if _, err := os.Lstat(h.run(run)); err != nil {
			return ""
		}
		connection, err := dial(h.run(run))
		if err != nil {
			continue
		}
		defer connection.Close()
		if writeOpening(connection, opening{Kind: pathStream}) != nil {
			return ""
		}
		path, _ := io.ReadAll(io.LimitReader(connection, 1<<20))
		return string(path)
	}
	return ""
}

// The systems allow about 104 characters for the path of a socket.
const socketPathLimit = 104

var directoryChange sync.Mutex

// atSocket calls use with the address of the socket in a directory. A long path
// is opened from inside of it.
func atSocket(directory string, use func(address string) error) error {
	address := filepath.Join(directory, "socket")
	if len(address) < socketPathLimit {
		return use(address)
	}
	directoryChange.Lock()
	defer directoryChange.Unlock()
	back, err := os.Open(".")
	if err != nil {
		return err
	}
	defer back.Close()
	if err := os.Chdir(directory); err != nil {
		return err
	}
	defer func() { _ = back.Chdir() }()
	return use("socket")
}

func dial(directory string) (connection net.Conn, err error) {
	err = atSocket(directory, func(address string) error {
		connection, err = net.DialTimeout("unix", address, 5*time.Second)
		return err
	})
	return connection, err
}

// record is what a host remembers about a command without its process.
type record struct {
	Version int    `json:"version"`
	Folder  string `json:"folder"`
	Name    string `json:"name"`
	// Outputs are those that existed when the command started.
	Outputs []string  `json:"outputs"`
	Started time.Time `json:"started"`
	// Ended is set with Exit, and with Output, the size of the output.
	Ended  bool  `json:"ended"`
	Exit   int   `json:"exit"`
	Output int64 `json:"output"`
}

func readRecord(directory string) (r record, err error) {
	body, err := os.ReadFile(filepath.Join(directory, "record.json"))
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(body, &r)
}

func (r record) write(ctx context.Context, directory string) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	root, err := platformfs.OpenRoot(directory, false)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.WriteFile(ctx, "record.json", body, true)
}

// keepUnused is how long the copy of a folder stays after its last use.
const keepUnused = 30 * 24 * time.Hour

// tidy removes copies that were not used for long, and what is left of commands
// that never started. Errors only leave files behind.
func (h home) tidy(ctx context.Context) {
	needed := map[string]bool{}
	entries, _ := os.ReadDir(h.runs())
	for _, entry := range entries {
		directory := filepath.Join(h.runs(), entry.Name())
		if t, known := h.traces(ctx, entry.Name()); t.begun {
			needed[known.Folder] = true
			continue
		}
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour && free(ctx, filepath.Join(directory, "lock")) {
			_ = os.RemoveAll(directory)
		}
	}
	entries, _ = os.ReadDir(filepath.Join(string(h), "work"))
	for _, entry := range entries {
		id := entry.Name()
		info, err := os.Lstat(h.used(id))
		if err != nil || needed[id] || time.Since(info.ModTime()) < keepUnused {
			continue
		}
		if release, unused, err := maintenance.TryLockExclusive(ctx, h.used(id)); err == nil && unused {
			_ = os.RemoveAll(h.work(id))
			release()
		}
	}
}
