//go:build linux || darwin

package terminal

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

func TestNewTerminal(t *testing.T) {
	file, other, err := NewTerminal()
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	size := Size{Rows: 40, Columns: 132}
	if err := Resize(other, size); err != nil {
		t.Fatal(err)
	}
	if got, err := SizeOf(file); err != nil || got != size {
		t.Fatal(got, err)
	}
	command := exec.Command("sh", "-c", `test -t 0 && test -t 1 && stty size && read -r line && echo "got $line" && read -r line; echo never`)
	command.Stdin, command.Stdout, command.Stderr = file, file, file
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewReader(other)
	expect := func(want string) {
		t.Helper()
		if line, err := lines.ReadString('\n'); err != nil || strings.TrimSpace(line) != want {
			t.Fatalf("%q, want %q: %v", line, want, err)
		}
	}
	expect("40 132")
	if _, err := other.WriteString("typed\n"); err != nil {
		t.Fatal(err)
	}
	expect("typed")
	expect("got typed")
	// The terminal turns Ctrl-C into a signal.
	if _, err := other.WriteString("\x03"); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	// macOS keeps a program until somebody read its output.
	go func() { _, _ = io.Copy(io.Discard, lines) }()
	if err := command.Wait(); err == nil || command.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGINT {
		t.Fatal(command.ProcessState)
	}
}

// TestModesOfAnotherTerminal moves the settings of one terminal to another.
func TestModesOfAnotherTerminal(t *testing.T) {
	open := func() *os.File {
		t.Helper()
		file, other, err := NewTerminal()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = file.Close(), other.Close() })
		return file
	}
	stty := func(file *os.File, arguments ...string) string {
		t.Helper()
		command := exec.Command("stty", arguments...)
		command.Stdin = file
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("stty %v: %v %s", arguments, err, output)
		}
		return string(output)
	}
	from, to := open(), open()
	stty(from, "intr", "^G", "susp", "undef", "erase", "^H", "-ixon", "-echoctl", "tostop", "-onlcr", "igncr")
	if stty(from, "-a") == stty(to, "-a") {
		t.Fatal("the settings are the same before")
	}
	modes, err := Modes(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetModes(to, modes); err != nil {
		t.Fatal(err)
	}
	if want, got := stty(from, "-a"), stty(to, "-a"); got != want {
		t.Errorf("want\n%s\ngot\n%s", want, got)
	}
	// Numbers that this system does not know are left out.
	if err := SetModes(to, []Mode{{200, 7}}); err != nil {
		t.Fatal(err)
	}
	if want, got := stty(from, "-a"), stty(to, "-a"); got != want {
		t.Errorf("want\n%s\ngot\n%s", want, got)
	}
}
