package maintenance

import (
	"context"
	"errors"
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
		release, err := outer(ctx, root)
		if err != nil {
			return nil, err
		}
		var inner func()
		var acquired bool
		if access == ProfileQuery {
			inner, acquired, err = tryProfileQuery(ctx, path)
		} else {
			inner, acquired, err = tryLockPair(ctx, path, mode)
		}
		if err != nil {
			release()
			return nil, err
		}
		if acquired {
			if err := ctx.Err(); err != nil {
				inner()
				release()
				return nil, err
			}
			return func() { inner(); release() }, nil
		}
		release()
		notify, err := wait(ctx, path)
		if err != nil {
			return nil, err
		}
		notify()
	}
}
