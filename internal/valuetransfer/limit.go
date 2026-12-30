package valuetransfer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/valuesync"
)

// maxStalls is how many waits in a row may bring no progress. Everyone behind
// the same address shares the provider's limit and can use it up.
const maxStalls = 2

// waitForLimit waits when err says that the provider limits requests for now.
// It reports whether to try again, and fails only after a cancellation.
func waitForLimit(ctx context.Context, title, detail string, err error) (bool, error) {
	var limited *valuesync.Failure
	if !errors.As(err, &limited) || limited.Reason != valuesync.RateLimited || limited.RetryAfter <= 0 {
		return false, nil
	}
	seconds := int64((limited.RetryAfter + time.Second - 1) / time.Second)
	defer progress.Begin(ctx, fmt.Sprintf("Waiting %ds for the %s request limit%s", seconds, title, detail))()
	timer := time.NewTimer(limited.RetryAfter)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		return true, nil
	}
}

// patiently repeats a request that changes nothing while the provider limits
// requests.
func patiently[T any](ctx context.Context, title string, request func() (T, error)) (T, error) {
	for stalls := 0; ; stalls++ {
		result, err := request()
		if err == nil || stalls == maxStalls {
			return result, err
		}
		again, canceled := waitForLimit(ctx, title, "", err)
		if canceled != nil {
			return result, canceled
		}
		if !again {
			return result, err
		}
	}
}

func readRemote(ctx context.Context, provider valuesync.Source, remote valuesync.Remote, origins bool) (map[string]valuesync.RemoteValue, error) {
	return patiently(ctx, provider.Title(), func() (map[string]valuesync.RemoteValue, error) {
		return provider.Read(ctx, remote, origins)
	})
}
