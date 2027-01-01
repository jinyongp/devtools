//go:build linux || darwin

package process

import (
	"context"
	"os"
	"syscall"
)

// OwnTerminal prepares a command in a terminal that belongs to this process
// alone, which leads its session. pause is called when the command stops, and
// the command continues after it returns.
func OwnTerminal(ctx context.Context, file *os.File, pause func(context.Context)) context.Context {
	group := syscall.Getpgrp()
	return context.WithValue(ctx, foregroundTTYKey{}, &ttySession{fd: int(file.Fd()), parentPgrp: group, shellPgrp: group, pause: pause})
}
