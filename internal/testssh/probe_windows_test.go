//go:build windows && sshprobe

// This file finds out what an SSH server on Windows allows. It runs only when
// it is asked for:
//
//	go test -tags=sshprobe -v ./internal/testssh
package testssh

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && strings.HasPrefix(os.Args[1], "probe-") {
		probe(os.Args[1], os.Args[2:])
		return
	}
	os.Exit(m.Run())
}

// probe is what the session starts.
func probe(name string, arguments []string) {
	switch name {
	case "probe-look":
		limits, size := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}, uint32(0)
		err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), &size)
		fmt.Printf("job: %v, flags %#x, breakaway allowed %v, kill on close %v\n", err, limits.BasicLimitInformation.LimitFlags,
			limits.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK != 0, limits.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE != 0)
		for _, variable := range []string{"USERPROFILE", "HOME", "LOCALAPPDATA", "USERNAME", "COMSPEC", "PATH", "SSH_CONNECTION", "PROBE"} {
			fmt.Printf("%s=%.300s\n", variable, os.Getenv(variable))
		}
		directory, err := os.Getwd()
		fmt.Println("directory:", directory, err)
		fmt.Println("elevated:", windows.GetCurrentProcessToken().IsElevated())
	case "probe-echo":
		_, _ = io.Copy(os.Stdout, os.Stdin)
	case "probe-exit":
		code, _ := strconv.Atoi(arguments[0])
		os.Exit(code)
	case "probe-start":
		// Two processes that outlive this one: inside the job, and outside of it.
		for file, flags := range map[string]uint32{arguments[0] + ".inside": 0, arguments[0] + ".outside": windows.CREATE_BREAKAWAY_FROM_JOB} {
			command := exec.Command(os.Args[0], "probe-beat", file)
			command.SysProcAttr = &windows.SysProcAttr{HideWindow: true, CreationFlags: flags | windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
			err := command.Start()
			fmt.Println(filepath.Base(file), err)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
	case "probe-beat":
		for i := range 100 {
			_ = os.WriteFile(arguments[0], []byte(strconv.Itoa(i)), 0600)
			time.Sleep(100 * time.Millisecond)
		}
	}
}

func TestProbe(t *testing.T) {
	daemon := filepath.Join(os.Getenv("SystemRoot"), "System32", "OpenSSH", "sshd.exe")
	for _, file := range []string{daemon, `C:\Program Files\OpenSSH\sshd.exe`, `C:\Program Files\Git\usr\bin\sshd.exe`} {
		info, err := os.Stat(file)
		t.Log(file, err == nil && !info.IsDir())
	}
	for _, name := range []string{"ssh", "ssh-keygen", "git", "powershell", "pwsh"} {
		path, err := exec.LookPath(name)
		t.Log(name, path, err)
	}
	if _, err := os.Stat(daemon); err != nil {
		output, err := exec.Command("powershell", "-NoProfile", "-Command", "Get-WindowsCapability -Online -Name OpenSSH.Server* | Format-List Name,State").CombinedOutput()
		t.Fatalf("no SSH server: %v\n%s", err, output)
	}
	directory := t.TempDir()
	file := func(name string) string { return filepath.Join(directory, name) }
	tools := filepath.Dir(daemon)
	for _, key := range []string{"host", "user"} {
		if output, err := exec.Command(filepath.Join(tools, "ssh-keygen.exe"), "-q", "-t", "ed25519", "-N", "", "-f", file(key)).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, output)
		}
	}
	slashes := func(path string) string { return filepath.ToSlash(path) }
	settings := fmt.Sprintf("ListenAddress 127.0.0.1\nHostKey %s\nAuthorizedKeysFile %s\nPidFile none\nStrictModes no\nPasswordAuthentication no\nSetEnv PROBE=set\nLogLevel DEBUG\n", slashes(file("host")), slashes(file("user.pub")))
	if err := os.WriteFile(file("sshd_config"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	_ = listener.Close()
	log := &bytes.Buffer{}
	server := exec.Command(daemon, "-D", "-e", "-f", file("sshd_config"), "-p", port)
	server.Stderr, server.WaitDelay = log, time.Second
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = server.Process.Kill()
		_ = server.Wait()
		t.Logf("server:\n%.6000s", log.String())
	}()
	for range 100 {
		if connection, err := net.Dial("tcp4", "127.0.0.1:"+port); err == nil {
			_ = connection.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	public, err := os.ReadFile(file("host.pub"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file("known_hosts"), fmt.Appendf(nil, "[127.0.0.1]:%s %s", port, public), 0600); err != nil {
		t.Fatal(err)
	}
	ssh := func(input io.Reader, line string) (*exec.Cmd, *bytes.Buffer) {
		command := exec.Command(filepath.Join(tools, "ssh.exe"), "-F", "none", "-p", port, "-i", file("user"), "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "UserKnownHostsFile="+file("known_hosts"), "-o", "GlobalKnownHostsFile=none", "127.0.0.1", line)
		output := &bytes.Buffer{}
		command.Stdin, command.Stdout, command.Stderr, command.WaitDelay = input, output, output, time.Second
		return command, output
	}
	run := func(name string, input io.Reader, line string) []byte {
		began := time.Now()
		command, output := ssh(input, line)
		stop := time.AfterFunc(time.Minute, func() { _ = command.Process.Kill() })
		err := command.Run()
		stop.Stop()
		t.Logf("%s: %v after %v\n%.1500q", name, err, time.Since(began).Round(time.Millisecond), output.String())
		return output.Bytes()
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program = `"` + program + `"`
	run("look", nil, program+" probe-look")
	run("exit code", nil, program+" probe-exit 7")
	run("a POSIX script", nil, `exec sh -c 'echo "$1"' sh mark`)
	run("cmd syntax", nil, "echo %OS% %PROCESSOR_ARCHITECTURE% $env:OS")
	all := make([]byte, 3<<20)
	for i := range all {
		all[i] = byte(i * 7 >> (i % 5))
	}
	if got := run("bytes", bytes.NewReader(all), program+" probe-echo"); !bytes.Equal(got, all) {
		t.Errorf("%d bytes came back of %d", len(got), len(all))
	}
	// PowerShell reads the raw input and writes a file.
	target := file("received")
	script := fmt.Sprintf(`$i=[Console]::OpenStandardInput();$o=[IO.File]::Create('%s');$i.CopyTo($o);$o.Close();(Get-FileHash -Algorithm SHA256 '%s').Hash`, target, target)
	words := utf16.Encode([]rune(script))
	encoded := make([]byte, 0, 2*len(words))
	for _, word := range words {
		encoded = append(encoded, byte(word), byte(word>>8))
	}
	run("powershell receives", bytes.NewReader(all), "powershell -NoProfile -NonInteractive -EncodedCommand "+base64.StdEncoding.EncodeToString(encoded))
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, all) {
		t.Errorf("%d bytes are in the file, %v", len(got), err)
	}
	// What outlives the connection.
	input, hold := io.Pipe()
	command, output := ssh(input, program+" probe-start "+file("beat"))
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	read := func(name string) string { text, _ := os.ReadFile(file(name)); return string(text) }
	t.Logf("connected: inside %s, outside %s\n%s", read("beat.inside"), read("beat.outside"), output.String())
	_ = command.Process.Kill()
	_ = hold.Close()
	_ = command.Wait()
	time.Sleep(time.Second)
	inside, outside := read("beat.inside"), read("beat.outside")
	time.Sleep(2 * time.Second)
	t.Logf("disconnected: inside %s then %s, outside %s then %s", inside, read("beat.inside"), outside, read("beat.outside"))
	if outside == "" || outside == read("beat.outside") {
		t.Error("the process outside of the job ended with the connection")
	}
}
