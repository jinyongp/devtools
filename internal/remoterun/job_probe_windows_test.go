package remoterun

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/jinyongp/devtools/internal/testssh"
	"golang.org/x/sys/windows"
)

func jobNow() string {
	limits, size := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}, uint32(0)
	err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), &size)
	return fmt.Sprintf("flags %#x %v", limits.BasicLimitInformation.LimitFlags, err)
}

func playProbe(depth string) {
	fmt.Println("depth", depth, "pid", os.Getpid(), "parent", os.Getppid(), jobNow())
	if len(depth) > 3 {
		return
	}
	executable, _ := os.Executable()
	for _, flags := range []uint32{windows.CREATE_BREAKAWAY_FROM_JOB, 0} {
		command := exec.Command(executable, "__session", "__job", depth+map[uint32]string{0: "n", windows.CREATE_BREAKAWAY_FROM_JOB: "b"}[flags])
		command.SysProcAttr = &windows.SysProcAttr{CreationFlags: flags}
		output, err := command.Output()
		fmt.Println("depth", depth, "flags", flags, "gives", err)
		fmt.Print(string(output))
	}
}

// TestProbeClient runs the program here that is not killed, and it tells where it
// is when it does not end.
func TestProbeClient(t *testing.T) {
	b, p := newBuilder(t), folder(t)
	c, _ := counted(b, 0, "sleep 0.1; echo 0 > made; exit 0")
	local := program(t, plan{Project: p.spot(), Arguments: c.Arguments, Home: b.home, Env: b.env})
	local.Env = append(os.Environ(), "TEST_STUCK=30s")
	said := bytes.Buffer{}
	local.Stdout, local.Stderr = &said, &said
	began := time.Now()
	err := local.Run()
	t.Logf("%v after %v\n%s", err, time.Since(began), said.String())
}

func TestProbeShells(t *testing.T) {
	for _, line := range []string{"uname -s", "uname -m", "echo $PROCESSOR_ARCHITECTURE $MSYSTEM $PROCESSOR_ARCHITEW6432", "cmd //c echo %PROCESSOR_ARCHITECTURE%"} {
		output, err := exec.Command(`C:\Program Files\Git\bin\bash.exe`, "-c", line).CombinedOutput()
		t.Logf("%s: %v %s", line, err, output)
	}
}

// TestProbeDamaged starts damaged programs with the shells of Windows.
func TestProbeDamaged(t *testing.T) {
	executable, _ := os.Executable()
	whole, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"empty": nil, "text": []byte("MZ nothing"), "zeros": make([]byte, 1<<20), "half": whole[:len(whole)/2], "start": whole[:4096], "other text": []byte("nothing at all")} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			if err := os.WriteFile(filepath.Join(directory, "tool.exe"), body, 0700); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				command := exec.Command("cmd.exe")
				command.SysProcAttr = &windows.SysProcAttr{CmdLine: `cmd.exe /c ".\tool.exe __remote serve"`}
				command.Dir = directory
				said := bytes.Buffer{}
				command.Stdout, command.Stderr, command.WaitDelay = &said, &said, time.Second
				in, _ := command.StdinPipe()
				began := time.Now()
				if err := command.Start(); err != nil {
					t.Fatal(err)
				}
				timer := time.AfterFunc(8*time.Second, func() {
					list, _ := exec.Command("tasklist", "/v", "/fo", "csv", "/nh").Output()
					for line := range strings.Lines(string(list)) {
						if !strings.Contains(line, `"N/A"`+"\r\n") {
							t.Log("window:", strings.TrimSpace(line))
						}
					}
					_ = command.Process.Kill()
				})
				err := command.Wait()
				timer.Stop()
				_ = in.Close()
				t.Logf("%v after %v: %s", err, time.Since(began), said.String())
			}
		})
	}
}

func TestProbeJobs(t *testing.T) {
	b := overSSH(t)
	executable, _ := os.Executable()
	for _, shell := range []string{os.Getenv("SystemRoot") + `\System32\cmd.exe`, `C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`} {
		t.Run(shell, func(t *testing.T) {
			server := b.server.(*testssh.Server)
			server.Shell(t, shell)
			for _, line := range []string{executable + " __session __job x", "exec " + executable + " __session __job x"} {
				if !strings.Contains(shell, "bash") && strings.HasPrefix(line, "exec") {
					continue
				}
				output, err := exec.Command(server.Command[0], append(append([]string{}, server.Command[1:]...), server.Address, strings.ReplaceAll(line, `\`, "/"))...).CombinedOutput()
				t.Logf("%s: %v\n%s", line, err, output)
			}
		})
	}
}
