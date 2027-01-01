//go:build !windows

package remoterun

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/terminal"
	"golang.org/x/sys/unix"
)

// screen is a terminal with a program in it.
type screen struct {
	t     *testing.T
	other *os.File
	file  *os.File
	// shown has everything that the program wrote so far.
	shown  chan []byte
	text   []byte
	seen   int
	ended  chan struct{}
	status *exec.Cmd
}

// streams tells what is not a terminal.
type streams struct {
	in          io.Reader
	out, errors *bytes.Buffer
}

// program runs a plan in a process of its own.
func program(t *testing.T, p plan) *exec.Cmd {
	t.Helper()
	text, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exec.Command(executable, "__client", string(text))
}

// open starts a plan in a new terminal. With a shell, the plan is a job of it.
func open(t *testing.T, p plan, other streams, environment ...string) *screen {
	t.Helper()
	return start2(t, program(t, p), other, environment...)
}

func start2(t *testing.T, command *exec.Cmd, other streams, environment ...string) *screen {
	t.Helper()
	s := &screen{t: t, shown: make(chan []byte, 1024), ended: make(chan struct{}), status: command}
	var err error
	if s.file, s.other, err = terminal.NewTerminal(); err != nil {
		t.Fatal(err)
	}
	if err := terminal.Resize(s.other, terminal.Size{Rows: 31, Columns: 97}); err != nil {
		t.Fatal(err)
	}
	command.Stdin, command.Stdout, command.Stderr = s.file, s.file, s.file
	attributes := &syscall.SysProcAttr{Setsid: true, Setctty: true}
	command.SysProcAttr = attributes
	if other.in != nil {
		command.Stdin = other.in
		attributes.Ctty = 1
	}
	if other.out != nil {
		command.Stdout = other.out
		if other.in != nil {
			attributes.Ctty = 2
		}
	}
	if other.errors != nil {
		command.Stderr = other.errors
		attributes.Setctty = other.in == nil || other.out == nil
	}
	command.Env = append(os.Environ(), environment...)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(s.shown)
		for {
			buffer := make([]byte, 4096)
			n, err := s.other.Read(buffer)
			if n > 0 {
				s.shown <- buffer[:n]
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		_ = command.Wait()
		close(s.ended)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		<-s.ended
		_, _ = s.file.Close(), s.other.Close()
	})
	return s
}

// until waits for a text that comes after what was waited for before.
func (s *screen) until(text string) {
	s.t.Helper()
	late := time.After(time.Minute)
	for {
		if at := bytes.Index(s.text[s.seen:], []byte(text)); at >= 0 {
			s.seen += at + len(text)
			return
		}
		select {
		case more, open := <-s.shown:
			if !open {
				s.t.Fatalf("no %q at the end of %q", text, s.text)
			}
			s.text = append(s.text, more...)
		case <-late:
			s.t.Fatalf("no %q in %q\n%s", text, s.text, s.processes())
		}
	}
}

// processes lists what runs, to tell why a program does not go on. The programs
// of the tests also show where they wait.
func (s *screen) processes() string {
	output, _ := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=,tpgid=,stat=,tty=,args=").Output()
	name := filepath.Base(os.Args[0])
	found := strings.Builder{}
	for line := range strings.Lines(string(output)) {
		// Long arguments are not needed.
		if fields := strings.Fields(line); len(fields) > 6 && (fields[5] != "?" && fields[5] != "??" || strings.Contains(line, name) || strings.Contains(line, "__remote")) {
			fmt.Fprintf(&found, "%.200s\n", strings.TrimSpace(line))
		}
	}
	_ = syscall.Kill(s.status.Process.Pid, syscall.SIGQUIT)
	for {
		select {
		case more, open := <-s.shown:
			if found.Write(more); open {
				continue
			}
		case <-time.After(time.Second):
		}
		return found.String()
	}
}

func (s *screen) types(text string) {
	s.t.Helper()
	if _, err := s.other.WriteString(text); err != nil {
		s.t.Fatal(err)
	}
}

// end waits for the program and returns its whole output and exit code.
func (s *screen) end() (string, int) {
	s.t.Helper()
	select {
	case <-s.ended:
	case <-time.After(time.Minute):
		s.t.Fatalf("it does not end: %q\n%s", s.text, s.processes())
	}
	for quiet := false; !quiet; {
		select {
		case more, open := <-s.shown:
			// macOS ends a terminal together with the program.
			quiet = !open
			s.text = append(s.text, more...)
		case <-time.After(50 * time.Millisecond):
			quiet = true
		}
	}
	return string(s.text), s.status.ProcessState.ExitCode()
}

// settings describes the terminal, to see that the program left it as it was.
func (s *screen) settings() string {
	settings, err := unix.IoctlGetTermios(int(s.other.Fd()), readTermios)
	if err != nil {
		s.t.Fatal(err)
	}
	return fmt.Sprintf("%+v", *settings)
}

// TestLikeHere runs the same commands here and on a host, and compares
// everything that the user sees.
func TestLikeHere(t *testing.T) {
	far := overSSH(t)
	// Sending devtools can take longer than a command may.
	if result, _, _, err := execute(t, far, folder(t), script("exit 4"), nil); err != nil || result.Code != 4 {
		t.Fatal(result, err)
	}
	for _, test := range []struct {
		name, script string
		// in and out tell which streams are not a terminal.
		in        string
		piped     bool
		out, errs bool
		// joined sends both kinds of output to one place, like 2>&1.
		joined bool
		act    func(s *screen)
	}{
		{name: "output", script: `echo one; echo two >&2; printf 'no end'`},
		{name: "exit code", script: `exit 7`},
		{name: "killed", script: `kill -KILL $$`},
		{name: "ended by a signal", script: `kill -TERM $$`},
		{name: "what is a terminal", script: `for i in 0 1 2; do test -t $i && echo $i; done; stty size; tty >/dev/null && echo yes`},
		{name: "piped input", script: `cat; for i in 0 1 2; do test -t $i && echo $i; done`, in: "a\nb\x00c\x03\x04\r\n", piped: true},
		{name: "empty input", script: `cat; echo end`, piped: true},
		{name: "input that nobody reads", script: `echo end`, in: strings.Repeat("x", 300000), piped: true},
		{name: "piped output", script: `printf 'a\nb\r\n\001'; echo problem >&2; for i in 0 1 2; do test -t $i && echo $i; done`, out: true},
		{name: "piped errors", script: `echo out; echo problem >&2; for i in 0 1 2; do test -t $i && echo $i; done`, errs: true},
		{name: "nothing is a terminal", script: `cat; echo problem >&2; for i in 0 1 2; do test -t $i && echo $i; done; echo out`, in: "typed", piped: true, out: true, errs: true},
		{name: "joined output", script: `for i in 1 2 3 4 5 6 7 8 9; do echo "out $i"; echo "problem $i" >&2; done; exit 3`, joined: true},
		{name: "typed lines", script: `echo ready; read a; echo "got $a"; read b; echo "got $b"`, act: func(s *screen) {
			s.until("ready")
			s.types("first\n")
			s.until("got first")
			s.types("se\x7fecond 한\x7f\n")
			s.until("got")
		}},
		{name: "end of input", script: `echo ready; cat; echo end`, act: func(s *screen) {
			s.until("ready")
			s.types("x\n")
			s.until("x\r\nx")
			s.types("\x04")
		}},
		{name: "ctrl-c", script: `trap 'echo caught; exit 5' INT; echo ready; while :; do sleep 0.02; done`, act: func(s *screen) {
			s.until("ready")
			s.types("\x03")
		}},
		{name: "ctrl-c without a trap", script: `echo ready; exec sleep 20`, act: func(s *screen) {
			s.until("ready")
			s.types("\x03")
		}},
		{name: "ctrl-c with piped input", script: `trap 'echo caught; exit 5' INT; echo ready; while :; do sleep 0.02; done`, piped: true, act: func(s *screen) {
			s.until("ready")
			s.types("\x03")
		}},
		{name: "a command that ignores ctrl-c", script: `trap '' INT; echo ready; sleep 0.5; echo done`, act: func(s *screen) {
			s.until("ready")
			s.types("\x03")
		}},
		// A shell tells about a program that a signal ended, so these have none.
		{name: "a signal", script: `trap 'echo term; exit 6' TERM; echo ready; while :; do :; done`, act: func(s *screen) {
			s.until("ready")
			_ = s.status.Process.Signal(syscall.SIGTERM)
		}},
		{name: "hang up", script: `trap 'echo hup; exit 6' HUP; echo ready; while :; do :; done`, act: func(s *screen) {
			s.until("ready")
			_ = s.status.Process.Signal(syscall.SIGHUP)
		}},
		{name: "resize", script: `trap 'stty size; exit 0' WINCH; echo ready; while :; do sleep 0.02; done`, act: func(s *screen) {
			s.until("ready")
			if err := terminal.Resize(s.other, terminal.Size{Rows: 12, Columns: 34}); err != nil {
				s.t.Fatal(err)
			}
		}},
		{name: "every key", script: `stty raw -echo; echo ready; dd bs=1 count=5 2>/dev/null | od -An -tx1; stty sane`, act: func(s *screen) {
			s.until("ready")
			s.types("\x03\x1a\x1b[A")
		}},
		{name: "raw output", script: `stty raw; printf 'a\nb'; stty sane; echo`},
		{name: "processes that stay", script: `sleep 30 & echo started`},
		{name: "a process that leaves the group", script: `(trap '' HUP TERM; : > up; sleep 0.4; echo late) & until [ -e up ]; do sleep 0.01; done; echo started; exit 3`},
		{name: "much output", script: `i=0; while [ $i -lt 20000 ]; do echo "line $i of a long output"; i=$((i+1)); done`, out: true},
		{name: "working directory", script: `echo "${PWD##*/}"; cat inside; ls; test "$PWD" = "$(pwd)" && echo same`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			run := func(b *builder) string {
				p := folder(t)
				if err := os.MkdirAll(filepath.Join(p.Folder, "sub"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(p.Folder, "sub/inside"), []byte("inside\n"), 0644); err != nil {
					t.Fatal(err)
				}
				other := streams{}
				if test.piped {
					other.in = strings.NewReader(test.in)
				}
				if test.out {
					other.out = &bytes.Buffer{}
				}
				if test.errs {
					other.errors = &bytes.Buffer{}
				}
				if test.joined {
					other.out = &bytes.Buffer{}
					other.errors = other.out
				}
				w := plan{Local: b == nil, Project: p.spot(), Arguments: []string{"sh", "-c", test.script}, Directory: "sub"}
				if b != nil {
					w.Home, w.Env, w.Client = b.home, b.env, b.client
				}
				s := open(t, w, other)
				before := s.settings()
				if test.act != nil {
					test.act(s)
				}
				text, code := s.end()
				if after := s.settings(); after != before && b != nil {
					t.Errorf("the terminal changed\nbefore %s\nafter  %s", before, after)
				}
				result := fmt.Sprintf("exit %d\n%q\n", code, text)
				for _, buffer := range []*bytes.Buffer{other.out, other.errors} {
					if buffer != nil {
						result += fmt.Sprintf("%q\n", buffer.String())
					}
				}
				return regexp.MustCompile(`tty\d+|pts/\d+`).ReplaceAllString(result, "TTY")
			}
			here := run(nil)
			for name, b := range map[string]*builder{"no network": newBuilder(t), "SSH": far} {
				if there := run(b); here != there {
					t.Errorf("here\n%.3000s\n%s\n%.3000s", here, name, there)
				}
			}
			if testing.Verbose() {
				t.Logf("%.300s", here)
			}
		})
	}
}
