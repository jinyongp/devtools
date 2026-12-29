package maintenance

import (
	"context"
	"errors"

	"github.com/jinyongp/devtools/internal/progress"
)

type ProfileAccess uint8

const (
	ProfileQuery ProfileAccess = iota // read-only open where supported
	ProfileRead
	ProfileWrite
	ProfileMaintenance // exclusive root for initial publication or recovery
)

// AcquireProfile always takes locks in root -> profile order. A contended
// profile is waited on alone, then immediately released. Re-entering through
// the root checks recovery again and opens the current lock files afresh.
// Callers must resolve the storage generation only after acquisition.
func AcquireProfile(ctx context.Context, root, path string, access ProfileAccess) (func(), error) {
	outer, wait, mode := AcquireShared, LockShared, lockShared
	switch access {
	case ProfileQuery:
		outer, wait = AcquireQuery, LockQueryShared
	case ProfileRead:
	case ProfileMaintenance:
		outer = AcquireExclusive
		fallthrough
	case ProfileWrite:
		wait, mode = LockExclusive, lockExclusive
	default:
		return nil, errors.New("invalid profile lock mode")
	}
	for {
		endWait := progress.Measure(ctx, "maintenance.wait")
		release, err := outer(ctx, root)
		endWait()
		if err != nil {
			return nil, err
		}
		endRoot := progress.Measure(ctx, "maintenance.held")
		var inner func()
		var acquired bool
		if access == ProfileQuery {
			inner, acquired, err = tryProfileQuery(ctx, path)
		} else {
			inner, acquired, err = tryLockPair(ctx, path, mode)
		}
		if err != nil {
			release()
			endRoot()
			return nil, err
		}
		if acquired {
			if err := ctx.Err(); err != nil {
				inner()
				release()
				endRoot()
				return nil, err
			}
			stage := "profile.read.held"
			if mode == lockExclusive {
				stage = "profile.write.held"
			}
			endHold := progress.Measure(ctx, stage)
			return func() { inner(); release(); endHold(); endRoot() }, nil
		}
		release()
		endRoot()
		stage := "profile.read.wait"
		if mode == lockExclusive {
			stage = "profile.write.wait"
		}
		endProfileWait := progress.Measure(ctx, stage)
		notify, err := wait(ctx, path)
		endProfileWait()
		if err != nil {
			return nil, err
		}
		notify()
	}
}
