//go:build !windows

package remoterun

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/testfs"
	"github.com/jinyongp/devtools/internal/testssh"
)

// overSSH returns a host behind the SSH server of the operating system.
func overSSH(t testing.TB) *builder {
	t.Helper()
	server := testssh.Start(t, "SHELL=/bin/sh", "LANG=C", raceExit)
	c := &remote.Client{
		Name: "builder", Address: server.Address, SSH: server.Command, Sockets: remote.SocketDirectory(server.Directory),
		Build: remote.Build{Version: "1.2.3", Commit: "c0ffee", Cache: testfs.TempDir(t), Sender: sender},
	}
	t.Cleanup(func() { _ = os.RemoveAll(c.Sockets) })
	return &builder{t: t, home: server.Home, client: c, server: server}
}

// processes lists the programs that run from the home of a host.
func (b *builder) processes() []string {
	output, err := exec.Command("ps", "-A", "-ww", "-o", "args=").Output()
	if err != nil {
		b.t.Fatal(err)
	}
	found := []string{}
	for line := range strings.Lines(string(output)) {
		if strings.Contains(line, b.root()) {
			found = append(found, strings.TrimSpace(line))
		}
	}
	return found
}

// cut ends the connections of a host, and nothing else there.
func (b *builder) cut() {
	b.t.Helper()
	if err := exec.Command("pkill", "-KILL", "-f", b.root()+".*__remote serve").Run(); err != nil {
		b.t.Fatal(err)
	}
}

// endHolder ends the process that holds a command, and not its connection.
func (b *builder) endHolder() {
	b.t.Helper()
	if err := exec.Command("pkill", "-KILL", "-f", b.root()+".*__remote hold").Run(); err != nil {
		b.t.Fatal(err)
	}
}

// restart ends everything that runs on a host, as a power failure does.
func (b *builder) restart() {
	b.t.Helper()
	for len(b.processes()) > 0 {
		_ = exec.Command("pkill", "-KILL", "-f", b.root()).Run()
		time.Sleep(5 * time.Millisecond)
	}
}

const programName = "devtools"

// login returns the variables of a login.
func login(home string) []string {
	return []string{"HOME=" + home, "SHELL=/bin/sh", "USER=builder", "PATH=" + os.Getenv("PATH")}
}

// session returns a command that runs like one of an SSH server.
func session(program string, arguments ...string) *exec.Cmd {
	command := exec.Command(program, arguments...)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return command
}

// playSession is not needed here.
func playSession([]string) int { return 1 }

// terminated are the exit codes of a command that another process stopped.
var terminated = []int{143}
