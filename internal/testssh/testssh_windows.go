package testssh

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/jinyongp/devtools/internal/testfs"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Server is a running SSH server. Windows gives its sessions the home directory
// of the user, so it only starts on a computer of CI.
type Server struct {
	// Command is the ssh program with the options to reach the server.
	Command []string
	// Address is the host for ssh, and Home the home directory of its sessions.
	Address, Home string

	command *exec.Cmd
	log     bytes.Buffer
}

// Start runs the SSH server of Windows. Without it, the test is skipped.
func Start(t testing.TB) *Server {
	t.Helper()
	if os.Getenv("CI") == "" {
		t.Skip("this would use the home directory of the user")
	}
	tools := filepath.Join(os.Getenv("SystemRoot"), "System32", "OpenSSH")
	daemon := filepath.Join(tools, "sshd.exe")
	if _, err := os.Stat(daemon); err != nil {
		t.Skip("this computer has no SSH server")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Address: "127.0.0.1", Home: home}
	directory := testfs.TempDir(t)
	file := func(name string) string { return filepath.Join(directory, name) }
	for _, key := range []string{"host", "user"} {
		if output, err := exec.Command(filepath.Join(tools, "ssh-keygen.exe"), "-q", "-t", "ed25519", "-N", "", "-f", file(key)).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, output)
		}
	}
	settings := strings.Join([]string{
		"ListenAddress 127.0.0.1", "HostKey " + filepath.ToSlash(file("host")), "AuthorizedKeysFile " + filepath.ToSlash(file("user.pub")),
		"PidFile none", "StrictModes no", "PasswordAuthentication no", "MaxStartups 100", "MaxSessions 100",
	}, "\n") + "\n"
	if err := os.WriteFile(file("sshd_config"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	_ = listener.Close()
	s.command = exec.Command(daemon, "-D", "-e", "-f", file("sshd_config"), "-p", port)
	s.command.Stderr, s.command.WaitDelay = &s.log, time.Second
	if err := s.command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Break()
		_ = s.command.Process.Kill()
		_ = s.command.Wait()
		if t.Failed() {
			t.Logf("SSH server:\n%s", s.log.String())
		}
	})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		connection, err := net.Dial("tcp4", "127.0.0.1:"+port)
		if err == nil {
			_ = connection.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	public, err := os.ReadFile(file("host.pub"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file("known_hosts"), fmt.Appendf(nil, "[127.0.0.1]:%s %s", port, public), 0600); err != nil {
		t.Fatal(err)
	}
	s.Command = []string{filepath.Join(tools, "ssh.exe"), "-F", "none", "-p", port, "-i", file("user"), "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "UserKnownHostsFile=" + file("known_hosts"), "-o", "GlobalKnownHostsFile=none"}
	return s
}

// Shell makes a program the shell of all sessions until the test ends.
func (s *Server) Shell(t testing.TB, program string) {
	t.Helper()
	key, _, err := registry.CreateKey(registry.LOCAL_MACHINE, `SOFTWARE\OpenSSH`, registry.SET_VALUE)
	if err == nil {
		err = key.SetStringValue("DefaultShell", program)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = key.DeleteValue("DefaultShell"), key.Close() })
}

// Break ends the connections, as a lost network does.
func (s *Server) Break() {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer windows.CloseHandle(snapshot)
	parents, servers := map[uint32]uint32{}, []uint32{}
	entry := windows.ProcessEntry32{}
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		parents[entry.ProcessID] = entry.ParentProcessID
		if strings.HasPrefix(strings.ToLower(windows.UTF16ToString(entry.ExeFile[:])), "sshd") {
			servers = append(servers, entry.ProcessID)
		}
	}
	for _, id := range servers {
		below := false
		for parent, steps := parents[id], 0; parent != 0 && steps < 10 && !below; parent, steps = parents[parent], steps+1 {
			below = parent == uint32(s.command.Process.Pid)
		}
		if !below {
			continue
		}
		if handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, id); err == nil {
			_ = windows.TerminateProcess(handle, 1)
			_ = windows.CloseHandle(handle)
		}
	}
}
