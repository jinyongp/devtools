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
			var timings []progress.Timing
			ctx = progress.WithTimingObserver(ctx, func(sample progress.Timing) {
				timings = append(timings, sample)
			})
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
			otherCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			release, err := AcquireExclusive(otherCtx, root)
			if err != nil {
				t.Fatal("profile waiter retained the root", err)
			}
			release()
			other, err := AcquireProfile(otherCtx, root, filepath.Join(root, "tasks", "b.lock"), ProfileWrite)
			if err != nil {
				t.Fatal(err)
			}
			other()
			cancel()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			want := "profile.read.wait"
			if mode == ProfileWrite || mode == ProfileMaintenance {
				want = "profile.write.wait"
			}
			if len(timings) != 3 || timings[0].Stage != "maintenance.wait" ||
				timings[1].Stage != "maintenance.held" || timings[2].Stage != want ||
				!timings[2].Canceled || timings[2].Duration <= 0 {
				t.Fatalf("unexpected lock measurements: %+v", timings)
			}
		})
	}
}
