package maintenance

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
)

func TestProfileWaitDoesNotPinMaintenance(t *testing.T) {
	for _, mode := range []ProfileAccess{ProfileRead, ProfileQuery, ProfileWrite, ProfileMaintenance} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(base, "data")
			path := filepath.Join(root, "tasks", "a.lock")
			unlock, err := LockExclusive(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			waiting := make(chan struct{}, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctx = progress.WithObserver(ctx, func(e progress.Event) {
				if !e.Finished {
					select {
					case waiting <- struct{}{}:
					default:
					}
				}
			})
			result := make(chan error, 1)
			go func() {
				done, err := AcquireProfile(ctx, root, path, mode)
				if done != nil {
					done()
				}
				result <- err
			}()
			select {
			case <-waiting:
			case err := <-result:
				t.Fatalf("contended lock skipped: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			release, err := AcquireExclusive(ctx, root)
			if err != nil {
				t.Fatal("profile waiter retained the root", err)
			}
			release()
			other, err := AcquireProfile(ctx, root, filepath.Join(root, "tasks", "b.lock"), ProfileWrite)
			if err != nil {
				t.Fatal(err)
			}
			other()
			cancel()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}
