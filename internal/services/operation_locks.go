package services

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

func singletonIdentity(profile, directory, command string) string {
	b, _ := json.Marshal([]string{profile, directory, command})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func (s Store) lockOperations(ctx context.Context) (func(), *protocol.Error) {
	release, err := tasks.LockShared(ctx, filepath.Join(s.root(), "operations.lock"))
	if err != nil {
		if ctx.Err() != nil {
			return nil, protocol.ContextError(ctx.Err())
		}
		return nil, storageErrorAt("lock_process_operation", err)
	}
	return release, nil
}

func (s Store) lockSingleton(ctx context.Context, identity string) (func(), *protocol.Error) {
	release, err := tasks.Lock(ctx, filepath.Join(s.root(), "operation-locks", "singleton-"+identity+".lock"))
	if err != nil {
		if ctx.Err() != nil {
			return nil, protocol.ContextError(ctx.Err())
		}
		return nil, storageErrorAt("lock_process_singleton", err)
	}
	return release, nil
}

// Existing executions supply immutable identity even after configuration changes.
// A new start uses the same canonical root identity as instance registration.
func (s Store) operationIdentity(ctx context.Context, q Request) (string, *protocol.Error) {
	id := q.ID
	if q.Action == "start" {
		id = q.RequestID
	} else if q.Action != "stop" && q.Action != "restart" {
		return "", failure("invalid_argument")
	}
	if r, e := s.readContext(ctx, id); e == nil {
		return singletonIdentity(r.Profile, r.Directory, r.Command), nil
	} else if q.Action != "start" || e.Code != "process_not_found" {
		return "", e
	}
	p, e := profilekey.ResolveProject(s.Data, q.Directory, "")
	if e != nil {
		return "", e
	}
	return singletonIdentity(p.Profile, p.Root, q.Command), nil
}

// CommandCandidates observes executions that may still be running or starting.
func (s Store) CommandCandidates(ctx context.Context, profile, directory, command string) ([]Record, *protocol.Error) {
	stored, _, e := s.scopedSingletonMetadata(ctx, profile, directory, command, true)
	if e != nil {
		return nil, e
	}
	stored = slices.DeleteFunc(stored, func(r Record) bool { return r.EndedAt != nil })
	return s.verifySingletonRecords(ctx, profile, directory, command, stored)
}

func (s Store) verifySingletonRecords(ctx context.Context, profile, directory, command string, stored []Record) ([]Record, *protocol.Error) {
	items := []Record{}
	for _, r := range stored {
		live, e := s.Status(ctx, r.ID)
		if e != nil && e.Code == "process_not_found" && r.EndedAt != nil {
			// A previously terminal history row may have been archived.
			continue
		}
		if e != nil {
			return nil, e
		}
		if live.Profile != profile || live.Directory != directory || live.Command != command {
			return nil, storageErrorAt("verify_execution_scope", nil)
		}
		items = append(items, live)
	}
	return items, nil
}

// LockPublication covers launch registration and its storage identity check.
func (s Store) LockPublication(ctx context.Context) (func(), *protocol.Error) {
	release, e := tasks.Lock(ctx, filepath.Join(s.root(), "publication.lock"))
	if e != nil {
		if condition := protocol.ContextError(ctx.Err()); condition != nil {
			return nil, condition
		}
		return nil, storageErrorAt("lock_launch_publication", e)
	}
	return release, nil
}

func (s Store) prepareLaunchContext(ctx context.Context, r Record, snapshots ...*network.ExecutionSnapshot) (*lockedLease, *protocol.Error) {
	release, e := s.LockPublication(ctx)
	if e != nil {
		return nil, e
	}
	defer release()
	if failure := profilekey.CheckStorageAddress(ctx, s.Data, r.Profile); failure != nil {
		return nil, failure
	}
	lease, e := s.prepareLaunchUnlocked(ctx, r, snapshots...)
	if e == nil {
		s.indexPublishedExecution(ctx, r)
	}
	return lease, e
}

func (s Store) prepareLaunch(r Record, snapshots ...*network.ExecutionSnapshot) (*lockedLease, *protocol.Error) {
	return s.prepareLaunchContext(context.Background(), r, snapshots...)
}

func (s Store) cleanupLaunchStagingContext(ctx context.Context) *protocol.Error {
	release, e := s.LockPublication(ctx)
	if e != nil {
		return e
	}
	defer release()
	return s.cleanupLaunchStagingUnlocked()
}

func (s Store) cleanupLaunchStaging() *protocol.Error {
	return s.cleanupLaunchStagingContext(context.Background())
}
