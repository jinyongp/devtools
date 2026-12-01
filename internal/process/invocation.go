package process

import (
	"errors"
	"os"

	"github.com/jinyongp/devtools/internal/protocol"
)

// ResolveInvocation checks the selected file and platform launch constraints
// without starting a child. Callers must pass the effective argv and environment.
func ResolveInvocation(args []string, dir string, env []string, managed bool) (string, *protocol.Error) {
	if e := ValidateExecInput(args, env); e != nil {
		return "", e
	}
	dir, e := invocationDirectory(dir)
	if e != nil {
		return "", e
	}
	path, e := LookPath(args[0], dir, env)
	if e != nil {
		return "", e
	}
	info, err := os.Stat(path)
	if err != nil || !IsExecutable(info) {
		reason := "not_found"
		if err == nil {
			reason = "not_executable"
		} else if errors.Is(err, os.ErrPermission) {
			reason = "permission_denied"
		}
		return "", protocol.NewError("command_not_found", "The selected executable was not found or is not executable.", 127, map[string]any{"reason": reason})
	}
	if e := ValidateResolvedInvocation(path, args[1:]); e != nil {
		return "", e
	}
	if managed {
		if e := validateManagedExecutable(path); e != nil {
			return "", e
		}
	}
	return path, nil
}
