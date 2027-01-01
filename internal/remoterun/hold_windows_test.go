package remoterun

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/terminal"
	"github.com/jinyongp/devtools/internal/testssh"
	"golang.org/x/sys/windows"
)

// TestServerThatLetsNothingLeave has an SSH server that ends every program with
// its connection. A command cannot be safe there.
func TestServerThatLetsNothingLeave(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	b.env = append(b.env, staying+"=1")
	const reason = "the SSH server or its shell ends every program with the connection"
	result, output, _, err := execute(t, b, p, script("echo not reached"), nil)
	if err == nil || !strings.Contains(err.Error(), reason) || result.Started || output != "" {
		t.Fatalf("%+v %v %q", result, err, output)
	}
	b.forgotten()
	if answer, err := b.inspect(p); err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("%+v %v", answer, err)
	}
}

func (b *builder) inspect(p Project) (Inspection, error) {
	b.t.Helper()
	connection, err := b.connect(b.t.Context())
	if err != nil {
		b.t.Fatal(err)
	}
	return p.Inspect(b.t.Context(), connection, nil)
}

// TestCommandInAConsole has a terminal on the other side.
func TestCommandInAConsole(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	run, err := p.Prepare(ctx, Command{Arguments: []string{"cmd", "/c", "mode con & echo there> made & exit 5"}})
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	run.start.Input, run.start.Output, run.start.Errors, run.start.Size = true, true, true, terminal.Size{Columns: 90, Rows: 20}
	connection, err := b.connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := bytes.Buffer{}
	result, err := run.Execute(ctx, connection, nil, &out, &out)
	t.Logf("%q", out.String())
	if err != nil || result.Code != 5 || result.Received.Files.Received != 1 || !strings.Contains(out.String(), "90") || !strings.Contains(out.String(), "20") {
		t.Fatalf("%+v %v", result, err)
	}
	b.forgotten()
}

// TestCtrlCInAConsole ends programs of Windows, which do not ask for Ctrl-C.
func TestCtrlCInAConsole(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	run, err := p.Prepare(ctx, Command{Arguments: []string{"cmd", "/c", "echo there> made & echo ready & ping -n 50 127.0.0.1 > nul"}})
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	run.start.Input, run.start.Output, run.start.Errors, run.start.Size = true, true, true, terminal.Size{Columns: 90, Rows: 20}
	connection, err := b.connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in, keys := io.Pipe()
	defer keys.Close()
	out, began, press := bytes.Buffer{}, time.Time{}, sync.Once{}
	show := writer(func(text []byte) error {
		if out.Write(text); strings.Contains(out.String(), "ready") {
			press.Do(func() {
				began = time.Now()
				// ping starts after that line.
				time.AfterFunc(time.Second, func() { _, _ = keys.Write([]byte("\x03")) })
			})
		}
		return nil
	})
	result, err := run.Execute(ctx, connection, in, show, show)
	if err != nil || uint32(result.Code) != uint32(windows.STATUS_CONTROL_C_EXIT) || result.Received.Files.Received != 1 || time.Since(began) > 20*time.Second {
		t.Fatalf("%+v %v after %v: %q", result, err, time.Since(began), out.String())
	}
	b.forgotten()
}

// TestShellsOfTheServer runs commands over the SSH server of Windows with every
// shell that a user can choose for it.
func TestShellsOfTheServer(t *testing.T) {
	system := os.Getenv("SystemRoot") + `\System32\`
	for name, shell := range map[string]string{
		"cmd": system + "cmd.exe", "powershell": system + `WindowsPowerShell\v1.0\powershell.exe`,
		"pwsh": `C:\Program Files\PowerShell\7\pwsh.exe`,
	} {
		t.Run(name, func(t *testing.T) {
			b, p := overSSH(t), repository(t)
			b.server.(*testssh.Server).Shell(t, shell)
			if answer, err := b.inspect(p); err != nil || answer.Git == "" {
				t.Fatalf("%+v %v", answer, err)
			}
			for range 2 {
				began := time.Now()
				c := script(`cat; git status --short; printf 'one\ntwo' > made; exit 7`)
				result, output, diagnostic, err := execute(t, b, p, c, strings.NewReader("a\r\nb\x00\xff\x1a"))
				if err != nil || result.Code != 7 || output != "a\r\nb\x00\xff\x1a" && !strings.HasPrefix(output, "a\r\nb\x00\xff\x1a?? made") || diagnostic != "" {
					t.Fatalf("%+v %v %q %q", result, err, output, diagnostic)
				}
				t.Log("after", time.Since(began))
				if made, err := os.ReadFile(filepath.Join(p.Folder, "made")); err != nil || string(made) != "one\ntwo" {
					t.Fatalf("%q %v", made, err)
				}
			}
			// It goes on without the connection.
			e := b.detached(p, script("echo first; sleep 2; echo last; exit 3"))
			b.server.Break()
			if result, output, err := b.attach(p, e); err != nil || result.Code != 3 || output != "last\n" {
				t.Fatalf("%+v %q %v", result, output, err)
			}
			b.settled(p)
		})
	}
}

// TestShellThatLetsNothingLeave has a shell with a job of its own, which its
// programs cannot leave.
func TestShellThatLetsNothingLeave(t *testing.T) {
	for _, shell := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`} {
		t.Run(filepath.Base(filepath.Dir(filepath.Dir(shell))), func(t *testing.T) {
			b, p := overSSH(t), folder(t)
			b.server.(*testssh.Server).Shell(t, shell)
			result, output, _, err := execute(t, b, p, script("echo not reached"), nil)
			if err == nil || !strings.Contains(err.Error(), "the SSH server or its shell ends every program with the connection") || result.Started || output != "" {
				t.Fatalf("%+v %v %q", result, err, output)
			}
			b.forgotten()
		})
	}
}
