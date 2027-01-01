package remoterun

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/process"
	"golang.org/x/sys/windows"
)

// show is a program that tells what it got. The first argument says what else it
// does.
func show(arguments []string) int {
	switch arguments[0] {
	case "sleep":
		time.Sleep(time.Minute)
	case "stay":
		// The streams stay open, too.
		executable, _ := os.Executable()
		other := exec.Command(executable, "__session", "__show", "sleep")
		other.Stdout, other.Stderr = os.Stdout, os.Stderr
		fmt.Println(other.Start())
		fmt.Printf("started <%d>\n", other.Process.Pid)
		return 3
	case "much":
		for i := range 50000 {
			fmt.Printf("line %d of a long output\n", i)
		}
	case "code":
		code, _ := strconv.ParseUint(arguments[1], 0, 32)
		windows.ExitProcess(uint32(code))
	default:
		directory, err := os.Getwd()
		inside, problem := os.ReadFile("inside")
		fmt.Printf("%q in %s with %q %v\n", arguments, filepath.Base(directory), inside, errors.Join(err, problem))
		for _, name := range []string{"PLAIN", "lower", "SEVERAL", "이름", "EMPTY"} {
			value, found := os.LookupEnv(name)
			fmt.Printf("%s %q %v\n", name, value, found)
		}
		input, err := io.ReadAll(os.Stdin)
		fmt.Printf("%d bytes %q %v\n", len(input), input[:min(len(input), 20)], err)
		_, _ = os.Stderr.WriteString("problem \xff\x00\r\n")
	}
	return 0
}

// TestWindowsLikeHere runs the same commands here and on a host, and compares
// everything that the user sees.
func TestWindowsLikeHere(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tells := func(arguments ...string) []string {
		return append([]string{executable, "__session", "__show"}, arguments...)
	}
	commands := map[string]struct {
		arguments []string
		in        string
	}{
		"arguments":             {arguments: tells("a b", `"quoted"`, `back\slash\`, `end \"`, "", "%PATH%", "^&|<>", "한글 ü", "*.txt", "'x'", "two\nlines")},
		"input":                 {arguments: tells("x"), in: "a\r\nb\x00\x1a\xffc"},
		"input nobody reads":    {arguments: tells("code", "0"), in: strings.Repeat("x", 300000)},
		"exit code 7":           {arguments: tells("code", "7")},
		"exit code 256":         {arguments: tells("code", "256")},
		"exit code -1":          {arguments: tells("code", "0xffffffff")},
		"a crash":               {arguments: tells("code", "0xc0000005")},
		"much output":           {arguments: tells("much")},
		"processes that stay":   {arguments: tells("stay")},
		"cmd":                   {arguments: []string{"cmd", "/c", "type inside & echo problem 1>&2 & cd & exit 5"}},
		"PowerShell":            {arguments: []string{"powershell", "-NoProfile", "-Command", "Get-Content inside; '한글'; [Console]::Error.WriteLine('problem'); exit 6"}},
		"script of cmd":         {arguments: []string{`.\tool.cmd`, "a b", "c&d", "한글"}},
		"refused argument":      {arguments: []string{`.\tool.cmd`, "%PATH%"}},
		"program of the folder": {arguments: []string{`.\tool.exe`, "__session", "__show", "x"}},
	}
	unstable := regexp.MustCompile(`[A-Za-z]:\\[^"\r\n]*\\(my project|files)`)
	started := regexp.MustCompile(`<(\d+)>`)
	play := func(t *testing.T, b *builder, name string) string {
		p := folder(t)
		put := func(name, text string) {
			if err := errors.Join(os.MkdirAll(filepath.Join(p.Folder, "sub"), 0755), os.WriteFile(filepath.Join(p.Folder, "sub", name), []byte(text), 0644)); err != nil {
				t.Fatal(err)
			}
		}
		put("inside", "inside\r\n")
		put("tool.cmd", "@echo off\r\necho 값\r\necho [%1] [%2] [%3]\r\nexit /b 9\r\n")
		if strings.Contains(commands[name].arguments[0], "tool.exe") {
			whole, err := os.ReadFile(executable)
			if err != nil {
				t.Fatal(err)
			}
			put("tool.exe", string(whole))
		}
		w := plan{Local: b == nil, Project: p.spot(), Arguments: commands[name].arguments, Directory: "sub"}
		if b != nil {
			w.Home, w.Env, w.Client = b.home, b.env, b.client
		}
		out, errs := bytes.Buffer{}, bytes.Buffer{}
		command := program(t, w)
		command.Env = append(os.Environ(), "PLAIN=a value", "lower=x=y;z", "SEVERAL=one\ntwo", "이름=값", "EMPTY=")
		command.Stdin, command.Stdout, command.Stderr = strings.NewReader(commands[name].in), &out, &errs
		began := time.Now()
		if err := command.Run(); command.ProcessState == nil || command.ProcessState.ExitCode() < 0 {
			t.Fatal(err)
		}
		if took := time.Since(began); took > 30*time.Second {
			t.Errorf("%s took %v", name, took)
		}
		if found := started.FindStringSubmatch(out.String()); found != nil {
			id, _ := strconv.ParseUint(found[1], 10, 32)
			if handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(id)); err == nil {
				if event, _ := windows.WaitForSingleObject(handle, 0); event != windows.WAIT_OBJECT_0 {
					t.Errorf("%s: a process stays", name)
				}
				_ = windows.CloseHandle(handle)
			}
		}
		shown := func(text string) string {
			return started.ReplaceAllString(unstable.ReplaceAllString(text, "FOLDER"), "ID")
		}
		return fmt.Sprintf("exit %#x\n%q\n%q", uint32(command.ProcessState.ExitCode()), shown(out.String()), shown(errs.String()))
	}
	// The console of this test belongs to all of CI, which uses UTF-8.
	if err := process.SpeakUTF8(); err != nil {
		t.Fatal(err)
	}
	here := map[string]string{}
	for name := range commands {
		here[name] = play(t, nil, name)
		t.Logf("%s: %.600s", name, here[name])
	}
	for name, start := range map[string]func(testing.TB) *builder{"no network": newBuilder, "SSH": overSSH} {
		t.Run(name, func(t *testing.T) {
			b := start(t)
			for name := range commands {
				if there := play(t, b, name); there != here[name] {
					t.Errorf("%s here\n%.3000s\nthere\n%.3000s", name, here[name], there)
				}
			}
			b.forgotten()
		})
	}
}
