//go:build !windows

package process

import (
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/protocol"
)

func invocationDirectory(dir string) (string, *protocol.Error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", protocol.NewError("io_error", "Cannot resolve execution directory.", 1, nil)
	}
	info, err := os.Stat(absolute)
	if err != nil || !info.IsDir() {
		return "", protocol.NewError("command_not_found", "Execution directory was not found or is not usable.", 127, nil)
	}
	return absolute, nil
}

func ValidateResolvedInvocation(string, []string) *protocol.Error { return nil }
