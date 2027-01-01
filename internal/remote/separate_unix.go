//go:build !windows

package remote

import (
	"os/exec"
	"syscall"
)

// separate keeps the keys of the terminal away from ssh. devtools decides what
// Ctrl-C means.
func separate(command *exec.Cmd) { command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
