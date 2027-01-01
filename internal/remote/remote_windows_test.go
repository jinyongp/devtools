package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/jinyongp/devtools/internal/testfs"
	"golang.org/x/sys/windows"
)

// The test binary is the devtools that is sent, and it stands in for ssh.
func TestMain(m *testing.M) {
	switch {
	case len(os.Args) > 1 && os.Args[1] == "__remote":
		executable, _ := os.Executable()
		found := regexp.MustCompile(`\\([^\\]+)-c0ffee(-[0-9a-f]{16})?-Windows`).FindStringSubmatch(executable)
		if found == nil {
			fmt.Fprintln(os.Stderr, "unknown version")
			os.Exit(1)
		}
		program := Program{Version: found[1], Commit: "c0ffee", Serve: func(_ context.Context, _ string, connection io.ReadWriter) error {
			_, err := io.Copy(io.Discard, connection)
			return err
		}}
		if err := program.Main(context.Background(), os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case len(os.Args) > 3 && os.Args[1] == "__ssh":
		os.Exit(session(os.Args[2], os.Args[3], os.Args[len(os.Args)-1]))
	}
	os.Exit(m.Run())
}

// session runs a command line like the SSH server of Windows does, which ends
// everything with the connection.
func session(shell, home, line string) int {
	job, err := windows.CreateJobObject(nil, nil)
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if err == nil {
		_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	}
	if err == nil {
		err = windows.AssignProcessToJobObject(job, windows.CurrentProcess())
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 255
	}
	option := "-c"
	if strings.EqualFold(filepath.Base(shell), "cmd.exe") {
		option = "/c"
	} else {
		line = strings.ReplaceAll(line, `"`, `\"`)
	}
	command := exec.Command(shell)
	command.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + shell + `" ` + option + ` "` + line + `"`}
	command.Dir, command.Env = home, append(os.Environ(), "HOME="+home, "USERPROFILE="+home)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	_ = command.Run()
	if command.ProcessState == nil {
		return 255
	}
	return command.ProcessState.ExitCode()
}

func eventually(t *testing.T, try func() error) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		err := try()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
}

func TestConnectToWindows(t *testing.T) {
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	system := os.Getenv("SystemRoot") + `\System32\`
	for name, shell := range map[string]string{
		"cmd": system + "cmd.exe", "powershell": system + `WindowsPowerShell\v1.0\powershell.exe`,
		"pwsh": `C:\Program Files\PowerShell\7\pwsh.exe`, "git": `C:\Program Files\Git\bin\bash.exe`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := os.Stat(shell); err != nil {
				t.Skip("not installed")
			}
			home := testfs.TempDir(t)
			client := &Client{
				Name: "builder", Address: "host", SSH: []string{program, "__ssh", shell, home}, Windows: filepath.Join(testfs.TempDir(t), "windows", "builder"),
				Build: Build{Version: "1.2.3", Commit: "c0ffee", Cache: testfs.TempDir(t), Sender: sender},
			}
			if messages := connect(t, client); fmt.Sprint(messages) != "["+sending+"]" {
				t.Fatal(messages)
			}
			for range 2 {
				if messages := connect(t, client); len(messages) != 0 {
					t.Fatal(messages)
				}
			}
			_, err := os.Lstat(client.Windows)
			if noted := err == nil; noted != (name != "git") {
				t.Fatal(err)
			}
			files := stored(t, home)
			if len(files) != 4 || !slices.ContainsFunc(files, func(file string) bool { return filepath.Base(file) == "devtools.exe" }) {
				t.Fatal(files)
			}
			// Its file is damaged, as by a power failure. cmd.exe does not answer then
			// when the beginning is right, which takes a minute here.
			path := ""
			for _, file := range files {
				if filepath.Base(file) == "devtools.exe" {
					path = filepath.Join(home, filepath.FromSlash(Home), file)
				}
			}
			whole, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, body := range [][]byte{make([]byte, 1<<20), whole[:len(whole)/2]} {
				// The program of the last connection is about to end.
				eventually(t, func() error { return os.WriteFile(path, body, 0700) })
				if messages := connect(t, client); fmt.Sprint(messages) != "["+sending+"]" {
					t.Fatal(messages)
				}
			}
			// What was sent does not run there.
			client.Build.Executable = filepath.Join(testfs.TempDir(t), "devtools.exe")
			if err := os.WriteFile(client.Build.Executable, []byte("MZ nothing"), 0700); err != nil {
				t.Fatal(err)
			}
			client.Build.Version = "1.2.4"
			var ready *NotReadyError
			if _, err := try(client); !errors.As(err, &ready) || !strings.HasPrefix(ready.Reason, "the devtools that was sent cannot run there: ") {
				t.Fatalf("%v (%T)", err, err)
			}
			t.Log(ready.Reason)
			// The home directory cannot take it.
			eventually(t, func() error { return os.RemoveAll(filepath.Join(home, ".local")) })
			if err := os.WriteFile(filepath.Join(home, ".local"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := try(client); !errors.As(err, &ready) || !strings.HasPrefix(ready.Reason, "devtools could not be stored there: ") {
				t.Fatalf("%v (%T)", err, err)
			}
			t.Log(ready.Reason)
		})
	}
}
