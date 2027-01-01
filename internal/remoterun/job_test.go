//go:build !windows

package remoterun

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestJobControl runs commands as jobs of an interactive shell, which decides
// who has the terminal.
func TestJobControl(t *testing.T) {
	shell, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	for _, test := range []struct {
		name, script string
		act          func(s *screen)
	}{
		// A trap that bash gets just before it reads would wait for the input.
		{"stop and go on", `trap 'on=1' CONT; echo ready; while [ -z "$on" ]; do sleep 0.02; done; echo again; read a; echo "got $a"`, func(s *screen) {
			s.types("job\n")
			s.until("ready")
			s.types("\x1a")
			s.until("Stopped")
			s.until("$ ")
			s.types("echo between\n")
			s.until("between\r\nbetween")
			s.until("$ ")
			s.types("fg\n")
			s.until("again")
			s.types("typed\n")
			s.until("got typed")
			s.until("$ ")
		}},
		{"go on in the background", `echo ready; for i in 1 2 3 4 5 6 7 8 9 10; do sleep 0.1; done; echo finished`, func(s *screen) {
			s.types("job\n")
			s.until("ready")
			s.types("\x1a")
			s.until("Stopped")
			s.until("$ ")
			s.types("bg\n")
			s.until("finished")
			s.types("echo prompt\n")
			s.until("prompt\r\n")
		}},
		{"stop twice", `echo ready; read a; echo "got $a"`, func(s *screen) {
			s.types("job\n")
			s.until("ready")
			for range 2 {
				s.types("\x1a")
				s.until("Stopped")
				s.until("$ ")
				s.types("fg\n")
				s.until("job")
				time.Sleep(200 * time.Millisecond)
			}
			s.types("typed\n")
			s.until("got typed")
			s.until("$ ")
		}},
		{"ctrl-c after going on", `echo ready; read a; echo never`, func(s *screen) {
			s.types("job\n")
			s.until("ready")
			s.types("\x1a")
			s.until("Stopped")
			s.until("$ ")
			s.types("fg\n")
			s.until("job")
			time.Sleep(200 * time.Millisecond)
			s.types("\x03")
			s.until("$ ")
			s.types("echo code $?\n")
			s.until("code 130")
			s.until("$ ")
		}},
		{"started in the background", `echo ready; sleep 0.3; echo finished`, func(s *screen) {
			s.types("job &\n")
			s.until("ready")
			s.types("echo prompt\n")
			s.until("prompt\r\n")
			s.until("finished")
		}},
		{"stopped command ended by the shell", `echo ready; read a`, func(s *screen) {
			s.types("job\n")
			s.until("ready")
			s.types("\x1a")
			s.until("Stopped")
			s.until("$ ")
			s.types("kill %1; fg; echo code $?\n")
			s.until("code 143")
			s.until("$ ")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			for _, local := range []bool{true, false} {
				where := map[bool]string{true: "here", false: "there"}[local]
				w := plan{Local: local, Project: folder(t).spot(), Arguments: []string{"bash", "-c", test.script}, Directory: "."}
				ended := func() {}
				if !local {
					b := newBuilder(t)
					w.Home, w.Env = b.home, b.env
					ended = b.forgotten
				}
				text, err := json.Marshal(w)
				if err != nil {
					t.Fatal(err)
				}
				program, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				start := filepath.Join(t.TempDir(), "job")
				if err := os.WriteFile(start, fmt.Appendf(nil, "#!/bin/sh\nexec '%s' __client '%s'\n", program, strings.ReplaceAll(string(text), "'", `'\''`)), 0700); err != nil {
					t.Fatal(err)
				}
				s := start2(t, exec.Command(shell, "--norc", "--noprofile", "-i"), streams{}, "PS1=$ ", "PATH="+filepath.Dir(start)+":"+os.Getenv("PATH"), "HISTFILE=")
				s.until("$ ")
				test.act(s)
				s.types("stty -a | grep -o ' -*echo ' ; exit\n")
				s.until("echo")
				shown, _ := s.end()
				if !regexp.MustCompile(`\n echo \r`).MatchString(shown) {
					t.Errorf("%s: the terminal stays changed: %q", where, shown)
				}
				if testing.Verbose() {
					t.Logf("%s: %q", where, shown)
				}
				ended()
			}
		})
	}
}

// TestLongPause stops a command for longer than a host waits for a sign of the
// other side. It has to stay stopped.
func TestLongPause(t *testing.T) {
	shell, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	b, p := newBuilder(t), folder(t)
	const silence = "TEST_SILENCE=300ms"
	b.env = append(b.env, silence)
	w := plan{Project: p.spot(), Arguments: []string{"sh", "-c", "echo ready; while :; do echo >> lines; sleep 0.02; done"}, Home: b.home, Env: b.env}
	command := program(t, w)
	line := "'" + strings.Join(command.Args, "' '") + "'"
	start := filepath.Join(t.TempDir(), "job")
	if err := os.WriteFile(start, []byte("#!/bin/sh\nexec "+line+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s := start2(t, exec.Command(shell, "--norc", "--noprofile", "-i"), streams{}, "PS1=$ ", "PATH="+filepath.Dir(start)+":"+os.Getenv("PATH"), "HISTFILE=", silence)
	s.until("$ ")
	s.types("job\n")
	s.until("ready")
	size := func() int64 {
		t.Helper()
		info, err := os.Stat(b.file("lines"))
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	// Longer than the silence, which the beat covers.
	time.Sleep(700 * time.Millisecond)
	s.types("\x1a")
	s.until("Stopped")
	s.until("$ ")
	before := size()
	time.Sleep(700 * time.Millisecond)
	if after := size(); after != before {
		t.Errorf("the command went on from %d to %d lines", before, after)
	}
	s.types("fg\n")
	for deadline := time.Now().Add(10 * time.Second); size() == before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the command did not go on")
		}
	}
	s.types("\x03")
	s.until("$ ")
	s.types("exit\n")
	if text, _ := s.end(); strings.Contains(text, "connection lost") {
		t.Errorf("%q", text)
	}
	b.settled(p)
}
