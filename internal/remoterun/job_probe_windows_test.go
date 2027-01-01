package remoterun

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/jinyongp/devtools/internal/process"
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

func playCtrlC(arguments []string) {
	if arguments[0] == "hears" {
		fmt.Println(process.HearCtrlC())
	}
	delay, _ := time.ParseDuration(arguments[1])
	console, err := process.NewConsole(90, 20, arguments[3] == "answers")
	if err != nil {
		fmt.Println(err)
		return
	}
	began, press := time.Now(), sync.Once{}
	go func() {
		all, buffer := "", make([]byte, 4096)
		for {
			n, err := console.Read(buffer)
			if all += string(buffer[:n]); strings.Contains(all, arguments[2]) {
				press.Do(func() {
					time.AfterFunc(delay, func() { began = time.Now(); _, _ = console.Write([]byte("\x03")) })
				})
			}
			if err != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(process.WithConsole(context.Background(), console), 30*time.Second)
	defer cancel()
	code, failure := process.ExecuteOwned(ctx, arguments[4:], ".", os.Environ(), nil, nil, nil, nil)
	fmt.Printf("code %#x %v, %v after the key\n", code, failure, time.Since(began))
}

// TestProbeCtrlC presses Ctrl-C at some moments.
func TestProbeCtrlC(t *testing.T) {
	executable, _ := os.Executable()
	chain := []string{"ready", "answers", "cmd", "/c", "echo ready& ping -n 12 127.0.0.1 > nul"}
	quiet := []string{"ready", "asks", "cmd", "/c", "echo ready& ping -n 12 127.0.0.1 > nul"}
	alone := []string{"TTL", "answers", "ping", "-n", "12", "127.0.0.1"}
	for _, c := range []struct {
		hears, delay string
		rest         []string
	}{
		{"ignores", "1s", chain}, {"hears", "1s", chain}, {"hears", "0s", chain}, {"hears", "5ms", chain}, {"hears", "30ms", chain}, {"hears", "100ms", chain}, {"hears", "300ms", chain},
		{"hears", "0s", quiet}, {"ignores", "0s", alone}, {"hears", "0s", alone}, {"hears", "0s", chain}, {"hears", "0s", chain},
	} {
		output, err := session(executable, append([]string{"__session", "__ctrl", c.hears, c.delay}, c.rest...)...).CombinedOutput()
		t.Logf("%s %s %q: %v %s", c.hears, c.delay, c.rest, err, output)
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
