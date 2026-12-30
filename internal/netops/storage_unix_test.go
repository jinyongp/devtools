//go:build !windows

package netops

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

// A lock file that cannot be opened is a storage failure, not an interrupted
// wait: repeating the command does not resolve it.
func TestApplySeparatesRefusedStorageFromACanceledWait(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires native permission enforcement")
	}
	s := Store{Data: t.TempDir()}
	root := filepath.Join(s.Data, "network-operations")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context, resources ...string) *protocol.Error {
		_, e := s.Apply(ctx, tasks.ID(), "input", resources, func(*Journal) (any, *protocol.Error) { return map[string]any{}, nil })
		return e
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if e := run(canceled, "listener/web"); e == nil || e.Code != "canceled" {
		t.Fatal(e)
	}
	if err := os.Chmod(root, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0700) })
	e := run(context.Background())
	if e == nil || e.Code != "io_error" || e.ExitCode != 1 || e.Details["reason"] != "access_denied" || e.Message != "Cannot acquire operation lock. Access was denied." {
		t.Fatal(e)
	}
}
