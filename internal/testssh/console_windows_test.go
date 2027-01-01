//go:build windows && sshprobe

package testssh

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// probeConsole tells what each of its streams is.
func probeConsole(report, mode string) {
	lines := []string{}
	for i, id := range []uint32{windows.STD_INPUT_HANDLE, windows.STD_OUTPUT_HANDLE, windows.STD_ERROR_HANDLE} {
		handle, err := windows.GetStdHandle(id)
		kind, typeErr := windows.GetFileType(handle)
		var settings uint32
		modeErr := windows.GetConsoleMode(handle, &settings)
		lines = append(lines, fmt.Sprintf("%d: handle %#x %v, type %d %v, console mode %#x %v", i, handle, err, kind, typeErr, settings, modeErr))
	}
	_ = os.WriteFile(report, []byte(strings.Join(lines, "\n")), 0600)
	fmt.Println("to output")
	fmt.Fprintln(os.Stderr, "to errors")
	switch mode {
	case "read":
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		fmt.Printf("read %q %v\n", line, err)
		os.Exit(7)
	case "wait":
		time.Sleep(20 * time.Second)
	case "handle":
		caught := make(chan os.Signal, 1)
		signal.Notify(caught)
		fmt.Println("caught", <-caught)
		os.Exit(9)
	}
}

type screen struct {
	mu   sync.Mutex
	text []byte
	over chan error
}

func (s *screen) read(from *os.File) {
	buffer := make([]byte, 4096)
	for {
		n, err := from.Read(buffer)
		s.mu.Lock()
		s.text = append(s.text, buffer[:n]...)
		s.mu.Unlock()
		if err != nil {
			s.over <- err
			return
		}
	}
}

func (s *screen) shown() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.text)
}

func TestConsole(t *testing.T) {
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	major, minor, build := windows.RtlGetNtVersionNumbers()
	t.Log("Windows", major, minor, build)
	for _, c := range []struct {
		name string
		// pipes are the streams that are not the console.
		pipes   [3]bool
		flags   uint32
		mode    string
		replies bool
		act     string
		plain   bool
	}{
		{name: "plain", mode: "read", plain: true},
		{name: "all", mode: "read"},
		{name: "all, inherit cursor, reply", mode: "read", flags: windows.PSEUDOCONSOLE_INHERIT_CURSOR, replies: true},
		{name: "all, inherit cursor, no reply", mode: "read", flags: windows.PSEUDOCONSOLE_INHERIT_CURSOR},
		{name: "output piped", mode: "read", pipes: [3]bool{false, true, false}},
		{name: "output and errors piped", mode: "read", pipes: [3]bool{false, true, true}},
		{name: "input piped", mode: "read", pipes: [3]bool{true, false, false}},
		{name: "ctrl-c", mode: "wait", act: "\x03"},
		{name: "ctrl-c handled", mode: "handle", act: "\x03"},
		{name: "close", mode: "wait", act: "close"},
		{name: "close handled", mode: "handle", act: "close"},
		{name: "resize", mode: "read", act: "resize"},
	} {
		t.Run(c.name, func(t *testing.T) {
			report := filepath.Join(t.TempDir(), "report")
			inRead, inWrite, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			outRead, outWrite, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			var console windows.Handle
			if err := windows.CreatePseudoConsole(windows.Coord{X: 80, Y: 24}, windows.Handle(inRead.Fd()), windows.Handle(outWrite.Fd()), c.flags, &console); err != nil {
				t.Fatal("create:", err)
			}
			_, _ = inRead.Close(), outWrite.Close()
			s := &screen{over: make(chan error, 1)}
			go s.read(outRead)
			attributes, err := windows.NewProcThreadAttributeList(2)
			if err != nil {
				t.Fatal(err)
			}
			defer attributes.Delete()
			if err := attributes.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, *(*unsafe.Pointer)(unsafe.Pointer(&console)), unsafe.Sizeof(console)); err != nil {
				t.Fatal("attribute:", err)
			}
			start := windows.StartupInfoEx{ProcThreadAttributeList: attributes.List()}
			start.Cb = uint32(unsafe.Sizeof(start))
			if !c.plain {
				start.Flags = windows.STARTF_USESTDHANDLES
			}
			handles, collected := []windows.Handle{}, make([]*screen, 3)
			var typed *os.File
			for i, target := range []*windows.Handle{&start.StdInput, &start.StdOutput, &start.StdErr} {
				if !c.pipes[i] {
					continue
				}
				read, write, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				theirs := write
				if i == 0 {
					theirs, typed = read, write
				} else {
					collected[i] = &screen{over: make(chan error, 1)}
					go collected[i].read(read)
				}
				if err := windows.SetHandleInformation(windows.Handle(theirs.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
					t.Fatal(err)
				}
				*target = windows.Handle(theirs.Fd())
				handles = append(handles, *target)
				defer theirs.Close()
			}
			if len(handles) > 0 {
				if err := attributes.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
					t.Fatal("handle list:", err)
				}
			}
			line, _ := windows.UTF16PtrFromString(`"` + program + `" probe-console "` + report + `" ` + c.mode)
			var child windows.ProcessInformation
			if err := windows.CreateProcess(nil, line, nil, nil, len(handles) > 0, windows.EXTENDED_STARTUPINFO_PRESENT, nil, nil, &start.StartupInfo, &child); err != nil {
				t.Fatal("start:", err)
			}
			defer windows.CloseHandle(child.Thread)
			defer windows.CloseHandle(child.Process)
			if c.replies {
				for range 100 {
					if strings.Contains(s.shown(), "\x1b[6n") {
						_, _ = inWrite.WriteString("\x1b[10;5R")
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			time.Sleep(700 * time.Millisecond)
			t.Logf("before the action: %q", s.shown())
			text, _ := os.ReadFile(report)
			t.Logf("streams:\n%s", text)
			if typed != nil {
				_, _ = typed.WriteString("piped\r\n")
			}
			switch c.act {
			case "close":
				began := time.Now()
				windows.ClosePseudoConsole(console)
				t.Log("closed after", time.Since(began))
			case "resize":
				t.Log("resize:", windows.ResizePseudoConsole(console, windows.Coord{X: 100, Y: 30}))
				fallthrough
			case "":
				_, _ = inWrite.WriteString("typed\r")
			default:
				_, _ = inWrite.WriteString(c.act)
			}
			state, err := windows.WaitForSingleObject(child.Process, 8000)
			var code uint32
			codeErr := windows.GetExitCodeProcess(child.Process, &code)
			t.Logf("wait %#x %v, exit code %#x %v", state, err, code, codeErr)
			if state != windows.WAIT_OBJECT_0 {
				_ = windows.TerminateProcess(child.Process, 1)
			}
			if c.act != "close" {
				select {
				case err := <-s.over:
					t.Log("output ended before the close:", err)
					s.over <- err
				case <-time.After(200 * time.Millisecond):
				}
				began := time.Now()
				windows.ClosePseudoConsole(console)
				t.Log("closed after", time.Since(began))
			}
			select {
			case err := <-s.over:
				t.Log("output ended:", err)
			case <-time.After(5 * time.Second):
				t.Error("output did not end")
			}
			t.Logf("all: %q", s.shown())
			for i, other := range collected {
				if other != nil {
					t.Logf("pipe %d: %q", i, other.shown())
				}
			}
		})
	}
}

// packed is a tar archive with one file.
func packed(name string, body []byte) []byte {
	var all bytes.Buffer
	z := gzip.NewWriter(&all)
	w := tar.NewWriter(z)
	_ = w.WriteHeader(&tar.Header{Name: name, Mode: 0700, Size: int64(len(body)), Typeflag: tar.TypeReg})
	_, _ = w.Write(body)
	_ = errors.Join(w.Close(), z.Close())
	return all.Bytes()
}

// unpacks tries to receive a program with tar.
func unpacks(t *testing.T, shell, home string, image []byte, run func(string, io.Reader, string) []byte) {
	path, err := exec.LookPath("tar")
	t.Log("tar here:", path, err)
	run("which tar", nil, "where.exe tar")
	run("arch", nil, "echo mark %PROCESSOR_ARCHITECTURE% $env:PROCESSOR_ARCHITECTURE")
	name := ".probe/received/" + shell + "/new.exe"
	all := packed(name, image)
	run("tar", bytes.NewReader(all), "tar -xzf -")
	got, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(name)))
	t.Logf("%s: %v, equal %v, %d bytes packed of %d", shell, err, bytes.Equal(got, image), len(all), len(image))
	run("the new program", nil, `.probe\received\`+shell+`\new.exe probe-exit 7`)
	run("half a tar", bytes.NewReader(all[:len(all)/2]), "tar -xzf -")
	run("the half program", nil, `.probe\received\`+shell+`\new.exe probe-exit 7`)
	if shell == "bash" {
		run("system", nil, `uname -s; uname -m; pwd; echo "$HOME"; command -v gzip sha256sum mktemp head`)
		run("slashes", nil, `exec "$HOME/.probe/bin/probe.exe" probe-exit 7`)
	}
}
