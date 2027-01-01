//go:build !windows

package remoterun

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/jinyongp/devtools/internal/process"
)

// signalContext ends with the first signal, as the one of devtools does.
func signalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	received := make(chan os.Signal, 1)
	signal.Notify(received, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() { cancel(process.SignalError{Signal: (<-received).(syscall.Signal)}) }()
	return ctx, func() { cancel(nil) }
}
