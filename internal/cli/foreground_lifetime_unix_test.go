//go:build linux || darwin

package cli

import (
	"bufio"
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/process"
)

func TestForegroundCancellationKeepsTerminalClientConnected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"interrupt", process.SignalError{Signal: syscall.SIGINT}},
		{"plain cancellation", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			client, stopClient := context.WithCancelCause(ctx)
			ownerCtx, stopOwner := context.WithCancelCause(ctx)
			defer stopOwner(nil)
			owner := &foregroundOwner{clientLost: make(chan struct{}), cancel: stopOwner}
			stopClient(tc.cause)
			forwardForegroundCancellation(client, writer, make(chan struct{}))
			if _, err := writer.Stat(); err != nil {
				t.Fatalf("client disconnected while delivering cancellation: %v", err)
			}
			go owner.watchClient(bufio.NewReader(reader))
			<-ownerCtx.Done()
			if !errors.Is(context.Cause(ownerCtx), tc.cause) {
				t.Fatal(context.Cause(ownerCtx))
			}
			select {
			case <-owner.clientLost:
				t.Fatal("Ctrl+C was misreported as client exit")
			default:
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-owner.clientLost:
			case <-ctx.Done():
				t.Fatal("client exit was not reported")
			}
		})
	}
}
