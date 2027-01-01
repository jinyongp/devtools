// Package remote reaches another computer with the operating system's ssh. That
// computer needs an SSH server only: devtools sends itself there and talks to
// its own copy over the connection.
package remote

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/releasefile"
)

// Client connects to one host.
type Client struct {
	// Name is how messages call the host. Address is what ssh gets, a host, an
	// alias of ~/.ssh/config, user@host or ssh://user@host:port.
	Name, Address string
	// SSH is the program with its first arguments, ssh when empty.
	SSH []string
	// Sockets is a private directory for reused connections, "" to reuse none.
	Sockets string
	// Windows is a file that notes that the host runs Windows, which the next
	// connection then knows. Without a name, nothing is noted.
	Windows string
	Build   Build
}

const (
	// answerWait is how long ssh tries to reach a host. loginWait also covers a
	// login that the user confirms, such as a key with a touch sensor.
	answerWait = 10 * time.Second
	loginWait  = 60 * time.Second
	// reuseWait is enough for a connection that worked before. ssh itself waits
	// without a limit when the other end of one is gone.
	reuseWait = 5 * time.Second
	reuseFor  = 10 * time.Minute
)

// UnreachableError reports a host that no connection can be made to.
type UnreachableError struct {
	Reason string
	// Silent is set for a host that gave no answer at all, as one that is off. To
	// find that out takes long.
	Silent bool
}

func (e *UnreachableError) Error() string { return "the host did not answer: " + e.Reason }

// LoginError reports a host that answered but did not let this user in, or that
// this user's ssh does not trust.
type LoginError struct{ Reason string }

func (e *LoginError) Error() string { return "the login failed: " + e.Reason }

// NotReadyError reports a host on which devtools cannot run.
type NotReadyError struct {
	Reason string
	// unfollowed is set when the shell there could not run a command line.
	unfollowed bool
}

func (e *NotReadyError) Error() string { return e.Reason }

// ErrNoSSH reports that this computer has no ssh program.
var ErrNoSSH = errors.New("ssh is not installed")

// CheckAddress rejects values that ssh would take for an option or that cannot
// name a host.
func CheckAddress(address string) error {
	if address == "" || address[0] == '-' || strings.ContainsFunc(address, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return errors.New("the address must be a host, user@host or an alias of ~/.ssh/config")
	}
	return nil
}

func (c *Client) arguments(command string) []string {
	arguments := []string{}
	// Nothing may ask a question, and nothing of this computer is handed on.
	for _, option := range []string{
		"BatchMode=yes", "ConnectTimeout=" + strconv.Itoa(int(answerWait/time.Second)),
		"ServerAliveInterval=10", "ServerAliveCountMax=3",
		"ForwardAgent=no", "ForwardX11=no", "ClearAllForwardings=yes", "PermitLocalCommand=no",
		"RemoteCommand=none", "RequestTTY=no", "LogLevel=ERROR",
	} {
		arguments = append(arguments, "-o", option)
	}
	if directory := c.sockets(); directory != "" {
		arguments = append(arguments, "-o", "ControlMaster=auto", "-o", "ControlPath="+directory+"/%C", "-o", fmt.Sprintf("ControlPersist=%d", int(reuseFor/time.Second)))
	} else {
		arguments = append(arguments, "-o", "ControlPath=none")
	}
	return append(arguments, "--", c.Address, command)
}

// sockets returns the directory for this address. ssh adds 40 characters for
// the resolved destination and 17 for a temporary name, and the systems allow
// about 104 for all of it.
func (c *Client) sockets() string {
	if c.Sockets == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(c.Address))
	directory := filepath.Join(c.Sockets, hex.EncodeToString(sum[:4]))
	if len(directory) > 104-1-40-17-1 || strings.ContainsAny(directory, `%" `) {
		return ""
	}
	return directory
}

// SocketDirectory returns the directory for Client.Sockets. The data directory
// of this user is often too long for it.
func SocketDirectory(data string) string {
	temporary := "/tmp"
	if resolved, err := filepath.EvalSymlinks(temporary); err == nil {
		temporary = resolved
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%d\x00%s", os.Getuid(), filepath.Clean(data)))
	return filepath.Join(temporary, "devtools-"+hex.EncodeToString(sum[:6]))
}

// reusable finds a connection of an earlier command.
func (c *Client) reusable() bool {
	entries, err := os.ReadDir(c.sockets())
	return err == nil && len(entries) > 0
}

// forget makes the next connection a new one. Commands that use the old one
// keep it.
func (c *Client) forget(ctx context.Context) {
	directory := c.sockets()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	program, first := c.program()
	_ = exec.CommandContext(ctx, program, append(first, "-o", "ControlPath="+directory+"/%C", "-O", "stop", "--", c.Address)...).Run()
	if entries, err := os.ReadDir(directory); err == nil {
		for _, entry := range entries {
			_ = os.Remove(filepath.Join(directory, entry.Name()))
		}
	}
}

func (c *Client) program() (string, []string) {
	if len(c.SSH) == 0 {
		return "ssh", nil
	}
	return c.SSH[0], append([]string{}, c.SSH[1:]...)
}

// Session is a connection to devtools on the host.
type Session struct {
	// Hello is what the other side told about itself.
	Hello Hello

	command *exec.Cmd
	in      io.WriteCloser
	out     *bufio.Reader
	closer  io.Closer
	errors  *tail
	ended   chan struct{}
	err     error
}

// Hello is the first line of devtools on the host.
type Hello struct {
	Build string `json:"build"`
	OS    string `json:"os"`
	Arch  string `json:"arch"`
}

var (
	errNoAnswer = errors.New("no answer in time")
	// errNoHello reports that the devtools there did not start, for example
	// because its file is damaged.
	errNoHello = errors.New("devtools did not start")
)

// Connect logs in, sends devtools when the host does not have this build, and
// starts it.
func (c *Client) Connect(ctx context.Context) (*Session, error) {
	if err := CheckAddress(c.Address); err != nil {
		return nil, err
	}
	if directory := c.sockets(); directory != "" {
		root, err := platformfs.OpenRoot(directory, true)
		if err != nil {
			return nil, fmt.Errorf("prepare the connection: %w", err)
		}
		_ = root.Close()
	}
	identity, err := c.Build.identity()
	if err != nil {
		return nil, err
	}
	reused := c.reusable()
	wait := loginWait
	if reused {
		wait = reuseWait
	}
	session, err := c.startThere(ctx, identity, wait, false)
	var unreachable *UnreachableError
	if reused && (errors.Is(err, errNoAnswer) || errors.As(err, &unreachable)) {
		c.forget(ctx)
		session, err = c.startThere(ctx, identity, loginWait, false)
	}
	if errors.Is(err, errNoHello) {
		session, err = c.startThere(ctx, identity, loginWait, true)
	}
	switch {
	case errors.Is(err, errNoAnswer):
		return nil, &UnreachableError{Reason: "the login did not finish within " + loginWait.String(), Silent: true}
	case errors.Is(err, errNoHello):
		return nil, &NotReadyError{Reason: err.Error()}
	}
	return session, err
}

// startThere starts devtools the way that the system of the host needs.
func (c *Client) startThere(ctx context.Context, identity string, wait time.Duration, resend bool) (*Session, error) {
	if c.Windows != "" {
		if _, err := os.Lstat(c.Windows); err == nil {
			if session, err := c.startWindows(ctx, identity, wait, resend); !errors.Is(err, errNotWindows) {
				return session, err
			}
			// Another computer has the address now.
			_ = os.Remove(c.Windows)
		}
	}
	session, err := c.start(ctx, identity, wait, resend)
	if !unfollowed(err) {
		return session, err
	}
	session, other := c.startWindows(ctx, identity, wait, resend)
	if errors.Is(other, errNotWindows) {
		return nil, err
	}
	if c.Windows != "" && os.MkdirAll(filepath.Dir(c.Windows), 0700) == nil {
		_ = os.WriteFile(c.Windows, nil, 0600)
	}
	return session, other
}

func unfollowed(err error) bool {
	var ready *NotReadyError
	return errors.As(err, &ready) && ready.unfollowed
}

// newMark returns what the first line from a host starts with that is not from
// its shell.
func newMark() string {
	nonce := make([]byte, 8)
	// Read never fails.
	_, _ = rand.Read(nonce)
	return "devtools-" + hex.EncodeToString(nonce)
}

// open runs a command line on the host and returns the rest of the line with the
// mark. The caller must call leave with its error, which ends the session then.
func (c *Client) open(ctx context.Context, mark, line string, wait time.Duration) (s *Session, rest string, leave func(error) error, err error) {
	program, first := c.program()
	s = &Session{command: exec.Command(program, append(first, c.arguments(line)...)...), errors: &tail{}, ended: make(chan struct{})}
	if err := s.begin(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			err = ErrNoSSH
		}
		return nil, "", nil, err
	}
	// Closing ends every read below.
	late := time.AfterFunc(wait, s.kill)
	stop := context.AfterFunc(ctx, s.kill)
	leave = func(err error) error {
		stop()
		if err != nil {
			s.end()
			if ctx.Err() != nil {
				err = ctx.Err()
			}
		}
		return err
	}
	rest, err = s.until(mark)
	if !late.Stop() && err != nil {
		err = errNoAnswer
	} else if err != nil {
		err = s.refused()
	}
	if err != nil {
		return nil, "", nil, leave(err)
	}
	return s, rest, leave, nil
}

// start runs the script of this package on the host and follows its answers.
func (c *Client) start(ctx context.Context, identity string, wait time.Duration, resend bool) (_ *Session, err error) {
	mark := newMark()
	s, line, leave, err := c.open(ctx, mark, startCommand(mark, identity, c.Build, resend), wait)
	if err != nil {
		return nil, err
	}
	defer func() { err = leave(err) }()
	goos, arch, err := platform(line)
	if err != nil {
		return nil, err
	}
	answer, err := s.line()
	if err != nil {
		return nil, s.broken()
	}
	if answer != "ready" {
		if err := c.send(ctx, s, answer, goos, arch); err != nil {
			return nil, err
		}
	}
	if !s.greeted(c.Build) {
		if answer == "ready" {
			return nil, errNoHello
		}
		return nil, s.broken()
	}
	return s, nil
}

// greeted reads the first line of devtools on the host.
func (s *Session) greeted(build Build) bool {
	line, err := s.line()
	return err == nil && json.Unmarshal([]byte(line), &s.Hello) == nil && s.Hello.Build == build.stamp()
}

// send answers a host that does not have this build.
func (c *Client) send(ctx context.Context, s *Session, answer, goos, arch string) error {
	kind, packed := strings.CutPrefix(answer, "send ")
	if !packed {
		return hostError(answer)
	}
	image, err := c.Build.image(ctx, goos, arch)
	if err != nil {
		return err
	}
	defer progress.Begin(ctx, "Sending devtools to "+c.Name)()
	body := image
	if kind == "gzip" {
		body = pack(image)
	}
	if _, err := fmt.Fprintf(s.in, "%d %s\n", len(body), releasefile.Checksum(image)); err != nil {
		return s.broken()
	}
	if _, err := s.in.Write(body); err != nil {
		// The host can have a reason, such as a full disk.
		if answer, readErr := s.line(); readErr == nil && answer != "ready" {
			return hostError(answer)
		}
		return s.broken()
	}
	if answer, err = s.line(); err != nil {
		return s.broken()
	}
	if answer != "ready" {
		return hostError(answer)
	}
	return nil
}

func platform(line string) (goos, arch string, err error) {
	system, processor, _ := strings.Cut(line, " ")
	goos = map[string]string{"Linux": "linux", "Darwin": "darwin", "Windows": "windows"}[system]
	arch = map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[processor]
	if goos == "" || arch == "" {
		return "", "", &NotReadyError{Reason: fmt.Sprintf("devtools does not run on %s", strings.TrimSpace(line))}
	}
	return goos, arch, nil
}

// hostError turns an answer of the script into an error.
func hostError(answer string) error {
	kind, reason, _ := strings.Cut(answer, " ")
	reason = strings.TrimSpace(reason)
	switch kind {
	case "damaged":
		return &NotReadyError{Reason: "the devtools that was sent arrived damaged"}
	case "blocked":
		status, text, _ := strings.Cut(reason, " ")
		if text == "" {
			text = "it ended with status " + status
		}
		return &NotReadyError{Reason: "the devtools that was sent cannot run there: " + text}
	case "error":
		return &NotReadyError{Reason: "devtools could not be stored there: " + reason}
	}
	return &NotReadyError{Reason: "unexpected answer " + strconv.Quote(answer)}
}

func (s *Session) begin() error {
	var err error
	if s.in, err = s.command.StdinPipe(); err != nil {
		return err
	}
	// Own pipes keep Wait from waiting for a connection that stays open after
	// the command for reuse.
	out, outWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	problems, problemWriter, err := os.Pipe()
	if err != nil {
		return errors.Join(err, out.Close(), outWriter.Close())
	}
	s.out, s.closer = bufio.NewReader(out), out
	s.command.Stdout, s.command.Stderr = outWriter, problemWriter
	separate(s.command)
	err = s.command.Start()
	_, _ = outWriter.Close(), problemWriter.Close()
	if err != nil {
		return errors.Join(err, out.Close(), problems.Close())
	}
	read := make(chan struct{})
	go func() {
		_, _ = io.Copy(s.errors, problems)
		close(read)
	}()
	go func() {
		s.err = s.command.Wait()
		select {
		case <-read:
		case <-time.After(200 * time.Millisecond):
		}
		_ = problems.Close()
		close(s.ended)
	}()
	return nil
}

// Read and Write talk to devtools on the host.
func (s *Session) Read(b []byte) (int, error)  { return s.out.Read(b) }
func (s *Session) Write(b []byte) (int, error) { return s.in.Write(b) }

// Close ends the session. The connection stays open for the next one. ssh ends
// after the other side did, which would take another round trip to wait for.
func (s *Session) Close() {
	_ = s.in.Close()
	go s.end()
}

// end closes the session and waits for both sides.
func (s *Session) end() {
	_ = s.in.Close()
	select {
	case <-s.ended:
	case <-time.After(time.Second):
		s.kill()
		<-s.ended
	}
	_ = s.closer.Close()
}

func (s *Session) kill() {
	_ = s.command.Process.Kill()
	_ = s.closer.Close()
}

const noiseLimit = 1 << 20

// until drops what the shell of the host prints first and returns the rest of
// the line that starts with the mark.
func (s *Session) until(mark string) (string, error) {
	for read := 0; read < noiseLimit; {
		line, err := s.line()
		if err != nil {
			return "", err
		}
		if rest, found := strings.CutPrefix(line, mark); found && (rest == "" || rest[0] == ' ') {
			return strings.TrimSpace(rest), nil
		}
		read += len(line) + 1
	}
	return "", errors.New("too much output")
}

// line reads one line of bounded length.
func (s *Session) line() (string, error) {
	var text []byte
	for {
		part, err := s.out.ReadSlice('\n')
		text = append(text, part...)
		if err == nil {
			return strings.TrimRight(string(text), "\r\n"), nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return "", err
		}
		if len(text) > noiseLimit {
			return "", errors.New("too much output")
		}
	}
}

// refused explains a session that ended before the script said anything.
func (s *Session) refused() error {
	<-s.endedOrKilled()
	reason := s.errors.last()
	var exit *exec.ExitError
	if !errors.As(s.err, &exit) || exit.ExitCode() != 255 {
		if reason == "" {
			reason = "its login shell ended at once"
		}
		return &NotReadyError{Reason: "no command could be started there: " + reason, unfollowed: true}
	}
	if reason == "" {
		// ssh tells why a login failed, but not that the connection ended after it.
		return &UnreachableError{Reason: "the connection ended"}
	}
	text := s.errors.text()
	for _, part := range []string{
		"ssh: connect to host ", "Could not resolve hostname", "timed out", "Connection closed by", "Connection reset by", "kex_exchange_identification", "banner exchange", "Broken pipe", "client_loop: ",
		// The process that shares a connection can lose it right after the login.
		"new control master", "Control master terminated", "from master failed", "master hello exchange failed", "master alive",
	} {
		if strings.Contains(text, part) {
			return &UnreachableError{Reason: reason, Silent: strings.Contains(text, "timed out")}
		}
	}
	return &LoginError{Reason: reason}
}

// broken explains a session that ended after the script started.
func (s *Session) broken() error {
	<-s.endedOrKilled()
	reason := s.errors.last()
	if reason == "" {
		reason = "the connection ended"
	}
	return &UnreachableError{Reason: reason}
}

// endedOrKilled waits for the exit status of a session without output.
func (s *Session) endedOrKilled() <-chan struct{} {
	select {
	case <-s.ended:
	case <-time.After(2 * time.Second):
		s.kill()
	}
	return s.ended
}

// tail keeps the end of what ssh and the host print as errors.
type tail struct {
	mu   sync.Mutex
	body []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.body = append(t.body, b...)
	if extra := len(t.body) - 16<<10; extra > 0 {
		t.body = append(t.body[:0], t.body[extra:]...)
	}
	return len(b), nil
}

func (t *tail) text() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.body)
}

// last returns the last line with printable characters only.
func (t *tail) last() string {
	lines := strings.Split(strings.TrimSpace(t.text()), "\n")
	return printable(lines[len(lines)-1])
}

func printable(line string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, line))
}
