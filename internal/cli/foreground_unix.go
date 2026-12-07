//go:build linux || darwin

package cli

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
)

const (
	foregroundOwnerCommand = "__process-foreground"
	foregroundInputLimit   = 2 * process.MaxExecutionInputBytes
	foregroundAccepted     = byte('a')
	foregroundCancel       = byte('c')
	foregroundPause        = byte('p')
	foregroundResume       = byte('r')
)

type foregroundArgsKey struct{}
type foregroundOwnerKey struct{}

type foregroundScope struct {
	Profile      string
	Directory    string
	IsolatedRoot string
	Command      string
}

func foregroundScopeFor(command execution.Command) foregroundScope {
	return foregroundScope{command.Project.Profile, command.Project.Root, command.Invocation.IsolatedRoot, command.Name}
}

type foregroundInput struct {
	Args       [][]byte
	Scope      foregroundScope
	ShellGroup int
}

type foregroundOwner struct {
	scope      foregroundScope
	shellGroup int
	events     *os.File
	resumed    chan struct{}
	clientLost chan struct{}
	cancel     context.CancelCauseFunc
}

// RunNative enables a separate owner for services launched by the CLI. Embedded
// callers of Run may supply their own runner and keep their original streams.
func (a *App) RunNative(ctx context.Context, args []string, streams IO) int {
	if len(args) == 1 && args[0] == foregroundOwnerCommand {
		return a.serveForeground(ctx, streams)
	}
	return a.Run(context.WithValue(ctx, foregroundArgsKey{}, args), args, streams)
}

func forwardForegroundService(ctx context.Context, streams IO, command execution.Command) (processResult, *protocol.Error, bool) {
	if owner, ok := ctx.Value(foregroundOwnerKey{}).(*foregroundOwner); ok {
		if len(command.Serve) == 0 || foregroundScopeFor(command) != owner.scope {
			return processResult{}, protocol.NewError("execution_scope_mismatch", "The service command changed before launch. Run the command again to use the current project configuration.", 3, nil), true
		}
		return processResult{}, nil, false
	}
	args, native := ctx.Value(foregroundArgsKey{}).([]string)
	if !native || len(command.Serve) == 0 || process.HasRunner(ctx) {
		return processResult{}, nil, false
	}
	input := foregroundInput{Scope: foregroundScopeFor(command), ShellGroup: process.ShellProcessGroup()}
	for _, arg := range args {
		input.Args = append(input.Args, []byte(arg))
	}
	code, condition := startForegroundOwner(ctx, streams, input)
	return processResult{ExitCode: code}, condition, true
}

func foregroundStartError() *protocol.Error {
	return protocol.NewError("io_error", "Cannot start the service execution manager.", 1, map[string]any{"phase": "register_execution"})
}

func startForegroundOwner(ctx context.Context, streams IO, input foregroundInput) (int, *protocol.Error) {
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return 0, condition
	}
	data, err := json.Marshal(input)
	if err != nil || len(data) > foregroundInputLimit {
		return 0, protocol.NewError("execution_input_too_large", "Service execution input exceeds the supported process limit.", 2, nil)
	}
	executable, err := os.Executable()
	if err != nil {
		return 0, foregroundStartError()
	}
	ownerInput, clientInput, err := os.Pipe()
	if err != nil {
		return 0, foregroundStartError()
	}
	defer ownerInput.Close()
	defer clientInput.Close()
	clientEvents, ownerEvents, err := os.Pipe()
	if err != nil {
		return 0, foregroundStartError()
	}
	defer clientEvents.Close()
	defer ownerEvents.Close()

	// The owner reports preparation progress and hands the terminal to the app.
	// The waiting client must stay quiet while they use it.
	defer progress.Suspend(ctx)()
	child := exec.Command(executable, foregroundOwnerCommand)
	child.Stdin, child.Stdout, child.Stderr = streams.In, streams.Out, streams.Err
	child.ExtraFiles = []*os.File{ownerInput, ownerEvents}
	if err := child.Start(); err != nil {
		return 0, foregroundStartError()
	}
	_ = ownerInput.Close()
	_ = ownerEvents.Close()
	if err := binary.Write(clientInput, binary.BigEndian, uint32(len(data))); err != nil {
		_ = clientInput.Close()
		_ = child.Wait()
		return 0, foregroundStartError()
	}
	if _, err := clientInput.Write(data); err != nil {
		_ = clientInput.Close()
		_ = child.Wait()
		return 0, foregroundStartError()
	}

	done := make(chan struct{})
	defer close(done)
	go forwardForegroundCancellation(ctx, clientInput, done)
	events := bufio.NewReader(clientEvents)
	if event, err := events.ReadByte(); err != nil || event != foregroundAccepted {
		_ = clientInput.Close()
		_ = child.Wait()
		return 0, foregroundStartError()
	}
	go handleForegroundPauses(ctx, events, clientInput, done)
	if err := child.Wait(); err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) {
			if status, ok := exited.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return 128 + int(status.Signal()), nil
			}
			return exited.ExitCode(), nil
		}
		return 0, protocol.NewError("io_error", "Cannot observe the service execution manager's exit. Inspect the service before retrying.", 1, map[string]any{"effects": "unknown"})
	}
	return 0, nil
}

func forwardForegroundCancellation(ctx context.Context, input *os.File, done <-chan struct{}) {
	select {
	case <-done:
		return
	case <-ctx.Done():
		event := foregroundCancel
		var signal process.SignalError
		if errors.As(context.Cause(ctx), &signal) {
			event = byte(signal.Signal)
		}
		// A canceled client is still waiting for cleanup and terminal return.
		// Reserve EOF for when the client actually goes away.
		if _, err := input.Write([]byte{event}); err != nil {
			_ = input.Close()
		}
	}
}

func handleForegroundPauses(ctx context.Context, events *bufio.Reader, input *os.File, done <-chan struct{}) {
	for {
		event, err := events.ReadByte()
		if err != nil || event != foregroundPause || ctx.Err() != nil {
			return
		}
		select {
		case <-done:
			return
		default:
		}
		if err := process.PauseForegroundJob(); err != nil {
			_ = input.Close()
			return
		}
		if _, err := input.Write([]byte{foregroundResume}); err != nil {
			return
		}
	}
}

func (a *App) serveForeground(ctx context.Context, streams IO) int {
	input, events := os.NewFile(3, "foreground-lifetime"), os.NewFile(4, "foreground-events")
	defer input.Close()
	defer events.Close()
	for _, file := range []*os.File{input, events} {
		syscall.CloseOnExec(int(file.Fd()))
		if info, err := file.Stat(); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			return 2
		}
	}
	reader := bufio.NewReader(input)
	var size uint32
	if err := binary.Read(reader, binary.BigEndian, &size); err != nil || size == 0 || size > foregroundInputLimit {
		return 2
	}
	data := make([]byte, size)
	var request foregroundInput
	if _, err := io.ReadFull(reader, data); err != nil || json.Unmarshal(data, &request) != nil {
		return 2
	}
	args := make([]string, len(request.Args))
	for i, arg := range request.Args {
		args[i] = string(arg)
	}
	root, err := parseRootOptions(args)
	if err != nil || !isForegroundInvocation(root.CommandArgs) {
		return 2
	}
	if _, err := events.Write([]byte{foregroundAccepted}); err != nil {
		return 2
	}
	ownerCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	owner := &foregroundOwner{
		scope: request.Scope, shellGroup: request.ShellGroup, events: events,
		resumed: make(chan struct{}, 1), clientLost: make(chan struct{}), cancel: cancel,
	}
	go owner.watchClient(reader)
	return a.Run(context.WithValue(ownerCtx, foregroundOwnerKey{}, owner), args, streams)
}

func isForegroundInvocation(args []string) bool {
	return len(args) > 0 && args[0] == "run" || len(args) > 1 && (args[0] == "command" || args[0] == "cmd") && args[1] == "run"
}

func (o *foregroundOwner) watchClient(reader *bufio.Reader) {
	for {
		event, err := reader.ReadByte()
		if err != nil {
			close(o.clientLost)
			o.cancel(nil)
			return
		}
		switch event {
		case foregroundCancel:
			o.cancel(nil)
		case foregroundResume:
			select {
			case o.resumed <- struct{}{}:
			default:
			}
		case byte(syscall.SIGINT), byte(syscall.SIGTERM), byte(syscall.SIGHUP):
			o.cancel(process.SignalError{Signal: syscall.Signal(event)})
		}
	}
}

func (o *foregroundOwner) pause(ctx context.Context) {
	if _, err := o.events.Write([]byte{foregroundPause}); err != nil {
		o.cancel(nil)
		return
	}
	select {
	case <-ctx.Done():
	case <-o.resumed:
	}
}

func enterForegroundOwner(ctx context.Context, in io.Reader) (context.Context, func(), *protocol.Error) {
	owner, ok := ctx.Value(foregroundOwnerKey{}).(*foregroundOwner)
	if !ok {
		return ctx, nil, nil
	}
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return ctx, nil, condition
	}
	// A terminal with TOSTOP suspends background writers. Keep the manager
	// quiet from detachment through claim release and execution publication.
	resume := progress.Suspend(ctx)
	owned, leave, err := process.OwnForegroundJob(ctx, in, owner.shellGroup, owner.pause, owner.clientLost)
	if err != nil {
		resume()
		return ctx, nil, foregroundStartError()
	}
	return owned, func() {
		leave()
		resume()
	}, nil
}
