package process

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/jinyongp/devtools/internal/location"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/protocol"
	"golang.org/x/sys/windows"
)

const batchCommandLineLimit = 8191

func prepareInvocation(ctx context.Context, args []string, dir string, env []string) (*exec.Cmd, *protocol.Error) {
	if len(args) == 0 {
		return nil, protocol.NewError("invalid_argument", "Specify a command to execute.", 2, nil)
	}
	for _, arg := range args {
		if strings.ContainsRune(arg, '\x00') {
			return nil, protocol.NewError("invalid_argument", "Command arguments cannot contain NUL.", 2, nil)
		}
	}
	dir, condition := invocationDirectory(dir)
	if condition != nil {
		return nil, condition
	}
	path := executablePath(ctx)
	if path == "" {
		var e *protocol.Error
		path, e = LookPath(args[0], dir, env)
		if e != nil {
			return nil, e
		}
	} else {
		if !filepath.IsAbs(path) {
			return nil, protocol.NewError("invalid_argument", "Prepared executable path must be absolute.", 2, nil)
		}
		var e *protocol.Error
		path, e = LookPath(path, dir, env)
		if e != nil {
			return nil, e
		}
	}
	interpreter, line, condition := windowsBatchInvocation(path, args[1:])
	if condition != nil {
		return nil, condition
	}
	cmd := exec.CommandContext(ctx, path, args[1:]...)
	cmd.Args[0] = args[0]
	if interpreter != "" {
		cmd = exec.CommandContext(ctx, interpreter)
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
	}
	cmd.Dir, cmd.Env = dir, env
	return cmd, nil
}

func invocationDirectory(dir string) (string, *protocol.Error) {
	canonical, err := location.ExistingDirectory(dir)
	if errors.Is(err, platformfs.ErrUnsafe) {
		return "", protocol.NewError("invalid_argument", "Windows execution requires a local NTFS directory.", 2, nil)
	}
	if err != nil {
		return "", protocol.NewError("command_not_found", "Execution directory was not found.", 127, nil)
	}
	return canonical, nil
}

// ValidateResolvedInvocation checks an already resolved executable and its
// arguments, excluding argv[0].
func ValidateResolvedInvocation(path string, args []string) *protocol.Error {
	_, _, condition := windowsBatchInvocation(path, args)
	return condition
}

func windowsBatchInvocation(path string, args []string) (string, string, *protocol.Error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ps1":
		return "", "", protocol.NewError("invalid_argument", "Run PowerShell scripts with powershell.exe/pwsh -File explicitly.", 2, nil)
	case ".cmd", ".bat":
		system, err := windows.GetSystemDirectory()
		if err != nil {
			return "", "", protocol.NewError("execution_failed", "Cannot locate the Windows command interpreter.", 126, nil)
		}
		interpreter := filepath.Join(system, "cmd.exe")
		line, condition := batchCommandLine(interpreter, path, args)
		return interpreter, line, condition
	default:
		return "", "", nil
	}
}

func batchCommandLine(interpreter, path string, args []string) (string, *protocol.Error) {
	if strings.ContainsAny(path, "\x00\r\n\"%") {
		return "", protocol.NewError("invalid_argument", "Batch script paths cannot contain NUL, CR/LF, double quote or percent.", 2, nil)
	}
	quoted, controlIndex := false, 0
	for index, arg := range args {
		if strings.ContainsAny(arg, "\x00\r\n%") {
			return "", batchArgumentError(index+1, "contains NUL, CR/LF or percent")
		}
		quoted = quoted || strings.ContainsRune(arg, '"')
		if controlIndex == 0 && strings.ContainsAny(arg, "&|<>()^!") {
			controlIndex = index + 1
		}
	}
	// A batch file can reparse its arguments again. When literal quotes change
	// the quote state on later passes, data must not turn into cmd operators.
	if quoted && controlIndex != 0 {
		return "", batchArgumentError(controlIndex, "contains a cmd control character in an invocation with literal double quotes")
	}

	var line strings.Builder
	line.WriteString(syscall.EscapeArg(interpreter))
	line.WriteString(` /d /e:on /v:off /s /c "`)
	line.WriteString(quoteBatchWord(path))
	for _, arg := range args {
		line.WriteByte(' ')
		if strings.ContainsRune(arg, '"') {
			// Quote for the native child, then protect that encoding when
			// cmd parses the invocation and when the script forwards %*.
			line.WriteString(escapeBatchPass(escapeBatchPass(syscall.EscapeArg(arg))))
		} else {
			line.WriteString(quoteBatchWord(arg))
		}
	}
	line.WriteByte('"')
	commandLine := line.String()
	if utf16Units(commandLine) > batchCommandLineLimit {
		return "", protocol.NewError("argv_too_large", "The encoded Windows batch command line exceeds cmd.exe's 8191-character limit.", 2, nil)
	}
	return commandLine, nil
}

func batchArgumentError(index int, reason string) *protocol.Error {
	message := fmt.Sprintf("Windows batch argument %d %s. Use a native executable for this argument.", index, reason)
	return protocol.NewError("invalid_argument", message, 2, map[string]any{"facts": map[string]any{"field": fmt.Sprintf("argv[%d]", index)}})
}

func quoteBatchWord(arg string) string {
	trailing := len(arg) - len(strings.TrimRight(arg, `\`))
	return `"` + arg + strings.Repeat(`\`, trailing) + `"`
}

func escapeBatchPass(arg string) string {
	var escaped strings.Builder
	for i := range len(arg) {
		if strings.ContainsRune("\"^ \t&|<>()[]!;,=*?\x60", rune(arg[i])) {
			escaped.WriteByte('^')
		}
		escaped.WriteByte(arg[i])
	}
	return escaped.String()
}
