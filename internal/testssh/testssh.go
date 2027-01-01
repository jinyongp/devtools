//go:build !windows

// Package testssh runs a throwaway SSH server of the operating system for the
// current user. Its sessions get another home directory, so nothing touches the
// files of this user.
package testssh

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/testfs"
)

// Server is a running SSH server.
type Server struct {
	// Command is the ssh program with the options to reach the server.
	Command []string
	// Address is the host for ssh, and Home the home directory of its sessions.
	Address, Home string
	// Directory holds the keys and settings.
	Directory string

	command *exec.Cmd
	log     bytes.Buffer
}

// Start runs a server with the given environment for its sessions. Tests on a
// computer without an SSH server are skipped, but not on CI.
func Start(t testing.TB, environment ...string) *Server {
	t.Helper()
	daemon := "/usr/sbin/sshd"
	if _, err := os.Stat(daemon); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("the SSH server of the operating system is required")
		}
		t.Skip("this computer has no SSH server")
	}
	s := &Server{Address: "127.0.0.1", Home: testfs.TempDir(t), Directory: testfs.TempDir(t)}
	file := func(name string) string { return filepath.Join(s.Directory, name) }
	for _, key := range []string{"host", "user"} {
		if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", file(key)).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, output)
		}
	}
	settings := strings.Join([]string{
		"ListenAddress 127.0.0.1", "HostKey " + file("host"), "AuthorizedKeysFile " + file("user.pub"),
		"PidFile none", "UsePAM no", "StrictModes no", "PasswordAuthentication no", "MaxStartups 100", "MaxSessions 100",
		"SetEnv HOME=" + s.Home + " " + strings.Join(environment, " "),
	}, "\n") + "\n"
	if err := os.WriteFile(file("sshd_config"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Stop()
		if t.Failed() {
			t.Logf("SSH server:\n%s", s.log.String())
		}
	})
	port := ""
	for range 5 {
		port = freePort(t)
		if s.run(daemon, port) {
			break
		}
		s.Stop()
	}
	if s.command == nil {
		t.Fatalf("the SSH server did not start:\n%s", s.log.String())
	}
	public, err := os.ReadFile(file("host.pub"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file("known_hosts"), fmt.Appendf(nil, "[127.0.0.1]:%s %s", port, public), 0600); err != nil {
		t.Fatal(err)
	}
	s.Command = []string{"ssh", "-F", "none", "-p", port, "-i", file("user"), "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "UserKnownHostsFile=" + file("known_hosts"), "-o", "GlobalKnownHostsFile=none"}
	return s
}

func freePort(t testing.TB) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	return port
}

func (s *Server) run(daemon, port string) bool {
	s.command = exec.Command(daemon, "-D", "-e", "-f", filepath.Join(s.Directory, "sshd_config"), "-p", port)
	s.command.Stderr = &s.log
	s.command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	s.command.WaitDelay = time.Second
	if s.command.Start() != nil {
		return false
	}
	for range 100 {
		connection, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, time.Second)
		if err == nil {
			_ = connection.Close()
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// Stop ends the server and its connections. That also ends the ssh processes
// which keep a connection for later commands.
func (s *Server) Stop() {
	if s.command == nil || s.command.Process == nil {
		return
	}
	for _, id := range s.Sessions() {
		_ = syscall.Kill(id, syscall.SIGKILL)
	}
	_ = s.command.Process.Kill()
	_ = s.command.Wait()
	s.command = nil
}

// Break ends the connections, as a lost network does. What they started goes on.
func (s *Server) Break() {
	for _, id := range s.Sessions() {
		name, _ := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(id)).Output()
		if strings.HasPrefix(filepath.Base(string(name)), "sshd") {
			_ = syscall.Kill(id, syscall.SIGKILL)
		}
	}
}

// Sessions returns the processes that serve connections.
func (s *Server) Sessions() []int {
	output, err := exec.Command("ps", "-A", "-o", "pid=,ppid=").Output()
	if err != nil {
		return nil
	}
	parents := map[int]int{}
	for line := range strings.Lines(string(output)) {
		var id, parent int
		if _, err := fmt.Sscan(line, &id, &parent); err == nil {
			parents[id] = parent
		}
	}
	result := []int{}
	for id := range parents {
		for parent := parents[id]; parent > 1; parent = parents[parent] {
			if parent == s.command.Process.Pid {
				result = append(result, id)
				break
			}
		}
	}
	return result
}
