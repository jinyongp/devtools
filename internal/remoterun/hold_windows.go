package remoterun

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/terminal"
	"golang.org/x/sys/windows"
)

type terminalSize = terminal.Size

// leadSession makes sure that Ctrl-Break for the command reaches nothing else, that
// Ctrl-C reaches the command, and that the other side can read its output.
func leadSession() error {
	return errors.Join(process.RequireDedicatedConsole(), process.SurviveLogoff(), process.HearCtrlC(), process.SpeakUTF8())
}

// again returns a command that runs another part of devtools on the host, and
// what it starts first. The SSH server of Windows sets the search path of the
// user for every program.
func (h *host) again(ctx context.Context, part string) (*exec.Cmd, string) {
	command := exec.CommandContext(ctx, h.program, "__remote", part)
	command.Env = os.Environ()
	return command, "devtools"
}

// startHolder starts a process outside of the job of this connection, which ends
// everything in it with the connection.
func startHolder(command *exec.Cmd) error {
	err := process.StartBeyondJob(command)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return errors.New("the SSH server or its shell ends every program with the connection")
	}
	return err
}

func endSession(holder *os.Process) { _ = holder.Kill() }

// createLog lets the directory be removed while a process has the file.
func createLog(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.FILE_APPEND_DATA|windows.SYNCHRONIZE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

// nickname puts the other name of devtools next to it. Only some users may
// create symbolic links. An earlier command can have made it.
func nickname(program string) {
	_ = os.Link(program, filepath.Join(filepath.Dir(program), "dvt.exe"))
}

// openStreams creates the streams of the command. Those that are a terminal on
// the other side stay nil, because they are the ones of a console.
func openStreams(s start) (e *ends, err error) {
	e = &ends{}
	opened := []*os.File{}
	defer func() {
		if err != nil {
			for _, file := range opened {
				_ = file.Close()
			}
		}
	}()
	pipe := func() (read, write *os.File) {
		if err == nil {
			if read, write, err = os.Pipe(); err == nil {
				opened = append(opened, read, write)
			}
		}
		return read, write
	}
	if !s.Input {
		read, write := pipe()
		e.in, e.input, e.endInput = read, write, sync.OnceFunc(func() { _ = write.Close() })
	}
	if !s.Output {
		read, write := pipe()
		e.out, e.outputs = write, append(e.outputs, source{toOutput, read})
	}
	if !s.Errors && s.Joined {
		e.errors = e.out
	} else if !s.Errors {
		read, write := pipe()
		e.errors, e.outputs = write, append(e.outputs, source{toErrors, read})
	}
	if err != nil || !s.Input && !s.Output && !s.Errors {
		return e, err
	}
	// The console is last, so there is none to close after a failure.
	console, err := process.NewConsole(s.Size.Columns, s.Size.Rows, s.Input)
	if err != nil {
		return nil, err
	}
	e.console, e.resize = console, func(size terminalSize) { console.Resize(size.Columns, size.Rows) }
	e.outputs = append(e.outputs, source{toTerminal, console})
	if s.Input {
		e.input, e.terminal = console, true
	}
	return e, nil
}

// own gives the command its console.
func (h *holder) own(ctx context.Context, e *ends) context.Context {
	if console, has := e.console.(*process.Console); has {
		return process.WithConsole(ctx, console)
	}
	return ctx
}
