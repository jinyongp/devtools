package remoterun

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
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
