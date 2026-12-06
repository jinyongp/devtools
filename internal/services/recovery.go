package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

type recoveryRecord struct {
	Execution string                 `json:"execution_id"`
	Scope     *process.RecoveryScope `json:"scope,omitempty"`
	Complete  bool                   `json:"complete,omitempty"`
}

const applicationRecovery = "recovery.json"
const readinessRecovery = "readiness-recovery.json"

type recoveryTarget struct {
	file  string
	scope process.RecoveryScope
}

func (s Store) observeOwnership(ctx context.Context, id, file string) context.Context {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return ctx
	}
	write := func(record recoveryRecord) *protocol.Error {
		record.Execution = id
		if err := tasks.WritePrivate(s.path(id, file), record); err != nil {
			return storageErrorAt("save_execution_ownership", err)
		}
		return nil
	}
	return process.WithOwnershipObserver(ctx, process.OwnershipObserver{
		Preparing: func() *protocol.Error { return write(recoveryRecord{}) },
		Started: func(pid int) *protocol.Error {
			scope, err := process.CaptureRecoveryScope(pid)
			if err != nil {
				// Short commands can already have exited. Leave the intent
				// unverified until the native runner confirms group cleanup.
				return nil
			}
			return write(recoveryRecord{Scope: &scope})
		},
		Cleaned: func() { _ = write(recoveryRecord{Complete: true}) },
	})
}

func (s Store) recoveryTargets(ctx context.Context, r Record) ([]recoveryTarget, error) {
	if !recoverableExecution(r) || r.IsolatedRoot != s.IsolatedRoot {
		return nil, process.ErrRecoveryUnverified
	}
	targets := make([]recoveryTarget, 0, 2)
	if r.recovery != nil {
		for _, target := range r.recovery {
			current, err := target.scope.Recheck(ctx)
			if err != nil {
				return nil, err
			}
			targets = append(targets, recoveryTarget{file: target.file, scope: current})
		}
		return targets, nil
	}
	for _, file := range []string{applicationRecovery, readinessRecovery} {
		var recorded recoveryRecord
		err := tasks.ReadPrivate(s.path(r.ID, file), &recorded)
		if errors.Is(err, os.ErrNotExist) {
			if file == readinessRecovery {
				continue
			}
			scope, err := s.legacyRecoveryScope(ctx, r)
			if err != nil {
				return nil, err
			}
			targets = append(targets, recoveryTarget{file: file, scope: scope})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", file, err)
		}
		if recorded.Execution != r.ID || recorded.Complete && recorded.Scope != nil {
			return nil, fmt.Errorf("invalid %s: %w", file, process.ErrRecoveryUnverified)
		}
		if recorded.Complete {
			continue
		}
		if recorded.Scope == nil || len(recorded.Scope.Members) == 0 {
			return nil, fmt.Errorf("missing ownership in %s: %w", file, process.ErrRecoveryUnverified)
		}
		scope, err := recorded.Scope.Recheck(ctx)
		if err != nil {
			return nil, fmt.Errorf("verify %s: %w", file, err)
		}
		targets = append(targets, recoveryTarget{file: file, scope: scope})
	}
	return targets, nil
}

func (s Store) legacyRecoveryScope(ctx context.Context, r Record) (process.RecoveryScope, error) {
	if r.Mode != "managed" || r.StartedAt == nil {
		return process.RecoveryScope{}, process.ErrRecoveryUnverified
	}
	owner, failure := s.Ports().ReadDetachedOwner(ctx, r.Instance, ports.RunOwner{Kind: "managed", ExecutionID: r.ID, Command: r.Command})
	if failure != nil {
		return process.RecoveryScope{}, failure
	}
	return process.InspectManagedRecovery(ctx, owner.PID, owner.Identity, r.CreatedAt, *r.StartedAt)
}

func recoverableExecution(r Record) bool {
	return (runtime.GOOS == "darwin" || runtime.GOOS == "linux") && (r.Mode == "managed" || r.Mode == "foreground") &&
		r.Cleanup.Scope == "process_group" && r.Command != "" && validID(r.ID)
}

// The command's singleton lock is held by the mutating caller. The previous
// execution lease remains locked across observation, signalling and publication.
func (s Store) recoverLostExecution(ctx context.Context, previous Record, before func(func(int) bool) *protocol.Error) (Result, *protocol.Error, bool) {
	if !recoverableExecution(previous) {
		return Result{}, nil, false
	}
	_, marked, failure := s.readLaunchMarker(previous.ID)
	if failure != nil || !marked {
		return Result{}, failure, failure != nil
	}
	lease, acquired, failure := s.claimLease(ctx, previous.ID, false)
	if failure != nil || !acquired {
		return Result{}, failure, failure != nil
	}
	defer lease.unlockClose()
	current, failure := s.readContext(ctx, previous.ID)
	if failure != nil {
		return Result{}, failure, true
	}
	if current.Profile != previous.Profile || current.Directory != previous.Directory || current.Command != previous.Command || current.Instance != previous.Instance || current.IsolatedRoot != previous.IsolatedRoot || current.Mode != previous.Mode {
		return Result{}, cleanupUnknown(previous), true
	}
	if current.EndedAt != nil && current.Cleanup.State == "complete" && !unverifiedOwnedCleanup(current) {
		return Result{Item: current, Changed: previous.EndedAt == nil}, nil, true
	}
	defer progress.Begin(ctx, "Recovering the previous execution's processes")()
	current.recovery = previous.recovery
	targets, err := s.recoveryTargets(ctx, current)
	if err != nil {
		if canceled := protocol.ContextError(ctx.Err()); canceled != nil {
			return Result{Item: current}, canceled, true
		}
		return Result{}, nil, false
	}
	if before != nil {
		if failure := before(func(pid int) bool {
			for _, target := range targets {
				if target.scope.OwnsPID(pid) {
					return true
				}
			}
			return false
		}); failure != nil {
			return Result{Item: current}, failure, true
		}
	}
	changed := false
	for _, target := range targets {
		path := s.path(current.ID, target.file)
		stopped, err := process.StopRecoveredGroup(ctx, target.scope, func(updated process.RecoveryScope) error {
			return tasks.WritePrivate(path, recoveryRecord{Execution: current.ID, Scope: &updated})
		})
		changed = changed || stopped
		if err != nil {
			condition := cleanupUnknown(current)
			condition.Message = "The previous execution's process cleanup remains unverified."
			condition.Details["phase"] = "recover"
			condition.Details["facts"] = map[string]any{"cleanup": CleanupStatus{Scope: "process_group", State: "unknown", Reason: "recovery_incomplete"}}
			if canceled := protocol.ContextError(ctx.Err()); canceled != nil {
				condition.ExitCode = canceled.ExitCode
			}
			return Result{Item: current, Changed: changed}, condition, true
		}
		if err := tasks.WritePrivate(path, recoveryRecord{Execution: current.ID, Complete: true}); err != nil {
			return Result{Item: current, Changed: changed}, protocol.WithEffects(storageErrorAt("save_execution_recovery", err), "unknown"), true
		}
	}
	now := time.Now().UTC()
	current.EndedAt, current.State, current.Reason, current.ExitCode = &now, "stopped", "controller_recovered", nil
	current.Cleanup = CleanupStatus{Scope: "process_group", State: "complete", Reason: "recovered_process_group"}
	s.finishInputPhase(&current)
	if err := writePrivate(s.path(current.ID, "record.json"), current); err != nil {
		return Result{Item: previous, Changed: changed}, protocol.WithEffects(storageErrorAt("save_execution_recovery", err), "unknown"), true
	}
	return Result{Item: current, Changed: true}, nil, true
}
