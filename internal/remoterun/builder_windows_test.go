package remoterun

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/testfs"
	"github.com/jinyongp/devtools/internal/testssh"
	"golang.org/x/sys/windows"
)

const programName = "devtools.exe"

// terminated are the exit codes of a command that another process stopped.
var terminated = []int{130, 137}

// login returns the variables of a login.
func login(home string) []string { return append(os.Environ(), "HOME=", "USERPROFILE="+home) }

// session returns a command that runs like one of the SSH server of Windows,
// which ends everything that it started with the connection.
func session(program string, arguments ...string) *exec.Cmd {
	executable, _ := os.Executable()
	return exec.Command(executable, append([]string{"__session", program}, arguments...)...)
}

// staying is the variable for a server that lets no program leave.
const staying = "TEST_STAYING"

// playSession runs a command in a job that ends with this process. The command
// ignores Ctrl-C, because it is the first one of a group.
func playSession(arguments []string) int {
	if arguments[0] == "__job" {
		playProbe(arguments[1])
		return 0
	}
	if arguments[0] == "__ctrl" {
		playCtrlC(arguments[1:])
		return 0
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 91
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
	if os.Getenv(staying) != "" {
		limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	}
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return 92
	}
	if err = windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		return 93
	}
	command := exec.Command(arguments[0], arguments[1:]...)
	command.SysProcAttr = &windows.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if _ = command.Run(); command.ProcessState == nil {
		return 94
	}
	return command.ProcessState.ExitCode()
}

// running returns the processes whose program is in the home of a host, with
// their parents.
func (b *builder) running() map[uint32]uint32 {
	b.t.Helper()
	root := strings.ToLower(b.root()) + `\`
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		b.t.Fatal(err)
	}
	defer windows.CloseHandle(snapshot)
	found := map[uint32]uint32{}
	entry := windows.ProcessEntry32{}
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, entry.ProcessID)
		if err != nil {
			continue
		}
		long := make([]uint16, windows.MAX_LONG_PATH)
		size := uint32(len(long))
		if windows.QueryFullProcessImageName(handle, 0, &long[0], &size) == nil {
			if name := windows.UTF16ToString(long[:size]); strings.HasPrefix(strings.ToLower(name), root) {
				found[entry.ProcessID] = entry.ParentProcessID
			}
		}
		_ = windows.CloseHandle(handle)
	}
	return found
}

// processes lists the programs that run from the home of a host.
func (b *builder) processes() []string {
	b.t.Helper()
	list := []string{}
	for id, parent := range b.running() {
		list = append(list, fmt.Sprint(id, " from ", parent))
	}
	return list
}

// cut ends the connections of a host, and nothing else there.
func (b *builder) cut() {
	b.t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, connection := range b.sessions {
		_ = connection.Kill()
	}
	b.sessions = nil
}

// endHolder ends the process that holds a command, and not its connection. That
// one started it.
func (b *builder) endHolder() {
	b.t.Helper()
	list := b.running()
	for id, parent := range list {
		if _, holds := list[parent]; holds {
			end(id)
			return
		}
	}
	b.t.Fatal(list)
}

func end(id uint32) {
	if handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, id); err == nil {
		_ = windows.TerminateProcess(handle, 1)
		_ = windows.CloseHandle(handle)
	}
}

// restart ends everything that runs on a host, as a power failure does.
func (b *builder) restart() {
	b.t.Helper()
	b.cut()
	for list := b.running(); len(list) > 0; list = b.running() {
		for id := range list {
			end(id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// overSSH returns a host behind the SSH server of the operating system.
func overSSH(t testing.TB) *builder {
	t.Helper()
	server := testssh.Start(t)
	c := &remote.Client{
		Name: "builder", Address: server.Address, SSH: server.Command, Windows: filepath.Join(testfs.TempDir(t), "windows"),
		Build: remote.Build{Version: "1.2.3", Commit: "c0ffee", Cache: testfs.TempDir(t), Sender: sender},
	}
	b := &builder{t: t, home: server.Home, client: c, server: server}
	t.Cleanup(func() {
		b.restart()
		_ = os.RemoveAll(b.root())
	})
	return b
}
