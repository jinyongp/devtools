package process

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A new hidden console separates the supervisor from the invoking terminal.
// It remains subject to any enclosing host Job; no breakaway is requested.
func StartDetached(command *exec.Cmd) error { return startDetached(command, 0) }

// StartBeyondJob is StartDetached for a process that the enclosing host Job must
// not end, like the one around each connection of an SSH server. Without that
// permission of the Job it fails with ERROR_ACCESS_DENIED.
func StartBeyondJob(command *exec.Cmd) error {
	return startDetached(command, windows.CREATE_BREAKAWAY_FROM_JOB)
}

func startDetached(command *exec.Cmd, flags uint32) error {
	if len(command.ExtraFiles) != 0 {
		return errors.New("Windows ExtraFiles require an explicit handle handoff")
	}
	attr := syscall.SysProcAttr{}
	if command.SysProcAttr != nil {
		attr = *command.SysProcAttr
	}
	if attr.ParentProcess != 0 || attr.NoInheritHandles || attr.CreationFlags&(windows.DETACHED_PROCESS|windows.CREATE_BREAKAWAY_FROM_JOB) != 0 {
		return errors.New("incompatible detached supervisor attributes")
	}
	attr.CreationFlags |= windows.CREATE_NEW_CONSOLE | flags
	attr.HideWindow = true
	command.SysProcAttr = &attr
	return command.Start()
}

var (
	consoleKernel         = windows.NewLazySystemDLL("kernel32.dll")
	getConsoleProcessList = consoleKernel.NewProc("GetConsoleProcessList")
	setConsoleCtrlHandler = consoleKernel.NewProc("SetConsoleCtrlHandler")
)

// Fail closed when an internal supervisor is invoked in a shared console.
func RequireDedicatedConsole() error {
	var pid uint32
	count, _, _ := getConsoleProcessList.Call(uintptr(unsafe.Pointer(&pid)), 1)
	if count != 1 || pid != uint32(os.Getpid()) {
		return errors.New("dedicated console required")
	}
	return nil
}

// SurviveLogoff keeps this process when somebody logs off. Windows tells every
// console process of its services about that, whoever it was, and the commands of
// its SSH server are among them. Without this, Go reports a SIGTERM.
func SurviveLogoff() error {
	handler := windows.NewCallback(answerLogoff)
	// The last handler is asked first.
	if ok, _, err := setConsoleCtrlHandler.Call(handler, 1); ok == 0 {
		return err
	}
	return nil
}

// HearCtrlC ends that this process ignores Ctrl-C. The SSH server of Windows
// starts its sessions like that, and every program passes it on to those that it
// starts.
func HearCtrlC() error {
	if ok, _, err := setConsoleCtrlHandler.Call(0, 0); ok == 0 {
		return err
	}
	return nil
}

// SpeakUTF8 makes UTF-8 the text of the console of this process, as "chcp 65001"
// does. Programs without a console of their own write their output that way, too.
// It would be the old code page of the language of Windows otherwise.
func SpeakUTF8() error {
	const utf8 = 65001
	return errors.Join(windows.SetConsoleCP(utf8), windows.SetConsoleOutputCP(utf8))
}

func answerLogoff(event uintptr) uintptr {
	if event == windows.CTRL_LOGOFF_EVENT {
		return 1
	}
	return 0
}
