package services

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
)

const foregroundVerificationTimeout = 3 * time.Second

// ForegroundReplacement freezes the target before prompts or input preparation.
// A non-nil selection with no predecessor permits a cold start only.
type ForegroundReplacement struct {
	previous string
	recovery []recoveryTarget
}

func (s Store) ObserveForegroundReplacement(ctx context.Context, command execution.Command) (*ForegroundReplacement, *protocol.Error) {
	defer progress.Begin(ctx, "Finding the execution to replace")()
	previous, failure := s.foregroundPredecessor(ctx, command, "", nil, "finding the execution to replace")
	if failure != nil {
		if failure.Code == "process_cleanup_unknown" {
			// The initial observation precedes network and port preparation.
			failure.Details["effects"] = "none"
		}
		return nil, failure
	}
	return &ForegroundReplacement{previous: previous.ID, recovery: previous.recovery}, nil
}

func (s Store) foregroundPredecessor(ctx context.Context, command execution.Command, pinned string, recovery []recoveryTarget, activity string) (Record, *protocol.Error) {
	// Existing installations may need to build the lookup from local metadata
	// once. The short verification deadline covers contacting the candidates.
	metadata, deferred, err := s.scopedSingletonMetadata(ctx, command.Project.Profile, command.Project.Root, command.Name, true)
	if err != nil {
		return Record{}, foregroundVerificationFailure(ctx, command, pinned, err, activity)
	}
	verify, cancel := context.WithTimeout(ctx, foregroundVerificationTimeout)
	records, err := s.verifySingletonRecords(verify, command.Project.Profile, command.Project.Root, command.Name, metadata)
	if err != nil {
		defer cancel()
		return Record{}, foregroundVerificationFailure(verify, command, pinned, err, activity)
	}
	if deferred && pinned == "" && !slices.ContainsFunc(records, func(r Record) bool {
		return r.EndedAt == nil && r.State != "interrupted"
	}) {
		// The legacy completion snapshot does not distinguish interrupted
		// executions. Load them when recovery can affect target selection.
		cancel()
		metadata, err = s.singletonMetadata(ctx, command.Project.Profile, command.Project.Root, command.Name)
		if err != nil {
			return Record{}, foregroundVerificationFailure(ctx, command, pinned, err, activity)
		}
		verify, cancel = context.WithTimeout(ctx, foregroundVerificationTimeout)
		records, err = s.verifySingletonRecords(verify, command.Project.Profile, command.Project.Root, command.Name, metadata)
		if err != nil {
			defer cancel()
			return Record{}, foregroundVerificationFailure(verify, command, pinned, err, activity)
		}
	}
	defer cancel()
	previous, err := s.selectForegroundPredecessor(verify, command, pinned, recovery, records)
	if err != nil {
		return Record{}, foregroundVerificationFailure(verify, command, pinned, err, activity)
	}
	return previous, nil
}

func (s Store) selectForegroundPredecessor(ctx context.Context, command execution.Command, pinned string, recovery []recoveryTarget, records []Record) (Record, *protocol.Error) {
	if ctx.Err() != nil {
		return Record{}, protocol.ContextError(ctx.Err())
	}
	var previous, interrupted Record
	var multipleInterrupted bool
	for _, candidate := range records {
		if candidate.State == "interrupted" {
			if candidate.StartedAt == nil {
				// An attempt lost before spawning cannot compete with the
				// execution it was preparing to replace.
				if targets, err := s.recoveryTargets(ctx, candidate); err == nil && len(targets) == 0 {
					continue
				}
			}
			multipleInterrupted = multipleInterrupted || interrupted.ID != ""
			interrupted = candidate
			continue
		}
		if candidate.EndedAt != nil {
			continue
		}
		if previous.ID != "" {
			return Record{}, foregroundSelectionError(command, "process_conflict", "Multiple executions match this command. Inspect them before choosing which execution to stop.")
		}
		previous = candidate
	}
	if previous.ID == "" {
		// The pinned predecessor may have finished while the replacement was being prepared.
		if pinned != "" {
			ended, err := s.Status(ctx, pinned)
			if err != nil {
				return Record{}, err
			}
			if ended.EndedAt != nil && ended.Cleanup.State == "complete" && s.leaseFree(ctx, ended.ID) {
				return ended, nil
			}
			ended.recovery = recovery
			return s.recoverablePredecessor(ctx, ended)
		}
		if multipleInterrupted {
			return Record{}, foregroundSelectionError(command, "process_conflict", "Multiple interrupted executions match this command. Recover them by execution ID before replacing the command.")
		}
		if interrupted.ID != "" {
			return s.recoverablePredecessor(ctx, interrupted)
		}
		return previous, nil
	}
	if !previous.Control.Stop || previous.Cleanup.Scope != ownedScope() || previous.StartedAt == nil {
		return Record{}, foregroundCleanupBlocked(previous, "prepare")
	}
	if previous.Profile != command.Project.Profile || previous.Directory != command.Project.Root || previous.Command != command.Name || previous.IsolatedRoot != s.IsolatedRoot || previous.Instance == "" {
		return Record{}, foregroundSelectionError(command, "execution_scope_mismatch", "The running execution could not be verified in this project's scope.")
	}
	return previous, nil
}

func (s Store) recoverablePredecessor(ctx context.Context, r Record) (Record, *protocol.Error) {
	if r.State == "interrupted" {
		_, marked, failure := s.readLaunchMarker(r.ID)
		if failure != nil {
			return Record{}, failure
		}
		if marked {
			if targets, err := s.recoveryTargets(ctx, r); err == nil {
				r.recovery = targets
				return r, nil
			}
			if canceled := protocol.ContextError(ctx.Err()); canceled != nil {
				return Record{}, canceled
			}
		}
	}
	return Record{}, foregroundCleanupBlocked(r, "prepare")
}

func foregroundSelectionError(command execution.Command, code, message string) *protocol.Error {
	project := command.Project
	action := ports.RunInspectionAction(nil, project.Profile, project.Root, command.Name, "")
	action.Message = "Inspect this command's executions and service claims."
	return protocol.NewError(code, message, 3, map[string]any{
		"phase": "prepare", "retry": "inspect_first",
		"target":   map[string]any{"kind": "command", "name": command.Name, "profile": project.Profile, "directory": project.Root},
		"remedies": []protocol.Remedy{action.Remedy(command.Invocation)},
	})
}

func foregroundCleanupBlocked(previous Record, phase string) *protocol.Error {
	condition := cleanupUnknown(previous)
	cleanup := previous.publicContract().Cleanup
	message := "Cleanup of the previous execution could not be verified."
	if cleanup.State == "complete" {
		message = "Release of the previous execution's controller lease could not be verified."
	}
	if phase == "prepare" {
		switch {
		case previous.Control.State == "lost":
			message = "The previous execution lost its controller."
		case previous.State == "starting":
			message = "The previous execution is still starting."
		case previous.Control.State == "unavailable":
			message = "The previous execution's controller could not be reached."
		}
	} else if cleanup.State == "not_requested" {
		condition.Details["facts"] = map[string]any{"cleanup": CleanupStatus{Scope: cleanup.Scope, State: "unknown", Reason: "stop_outcome_unknown"}}
	}
	condition.Message = fmt.Sprintf("Could not replace %q. %s", previous.Command, message)
	condition.Details["phase"] = phase
	if previous.Command != "" && previous.Profile != "" && previous.Directory != "" {
		action := ports.RunInspectionAction(nil, previous.Profile, previous.Directory, previous.Command, "")
		action.Message = "Inspect this command's service claims and TCP listeners."
		if cleanup.State != "complete" {
			action.Message += " A process from the previous execution may still be running."
		}
		condition.Details["remedies"] = []protocol.Remedy{action.Remedy(protocol.InvocationContext{IsolatedRoot: previous.IsolatedRoot})}
	}
	return condition
}

// lockForegroundLaunch joins the same admission order as Apply without a
// request receipt. The process controller releases it once startup is recorded.
func (s Store) lockForegroundLaunch(ctx context.Context, command execution.Command) (func(), *protocol.Error) {
	defer progress.Begin(ctx, "Waiting to start the service")()
	operations, err := s.lockOperations(ctx)
	if err != nil {
		return nil, foregroundWaitFailure(ctx, err, "waiting for another process operation")
	}
	singleton, err := s.lockSingleton(ctx, singletonIdentity(command.Project.Profile, command.Project.Root, command.Name))
	if err != nil {
		operations()
		return nil, foregroundWaitFailure(ctx, err, "waiting for another launch of this service")
	}
	return sync.OnceFunc(func() {
		singleton()
		operations()
	}), nil
}

func foregroundWaitFailure(ctx context.Context, failure *protocol.Error, activity string) *protocol.Error {
	condition := protocol.ContextError(ctx.Err())
	if condition == nil || failure != nil && failure.Code != condition.Code {
		return failure
	}
	message := "Execution canceled while "
	if condition.Code == "deadline_exceeded" {
		message = "Timed out "
	}
	condition.Message = message + activity + "."
	condition.Details = map[string]any{"phase": "prepare", "effects": "none"}
	return condition
}

func (s Store) recheckForegroundReplacement(ctx context.Context, prepared execution.Prepared, selection *ForegroundReplacement) (Record, *protocol.Error) {
	command := prepared.Command
	ctx, cancel := context.WithTimeout(ctx, foregroundVerificationTimeout)
	defer cancel()
	previous, err := s.foregroundPredecessor(ctx, command, selection.previous, selection.recovery, "verifying the execution to replace")
	if err != nil {
		return Record{}, err
	}
	if previous.ID != selection.previous {
		return Record{}, foregroundSelectionError(command, "process_conflict", "The matching execution changed while preparing the replacement. Inspect the current execution before trying again.")
	}
	for _, assignment := range prepared.Assignments {
		if previous.ID != "" && previous.Instance != assignment.Instance.ID {
			return Record{}, foregroundSelectionError(command, "execution_scope_mismatch", "The running execution belongs to a different project instance.")
		}
	}
	return previous, nil
}

func foregroundVerificationFailure(ctx context.Context, command execution.Command, previous string, failure *protocol.Error, activity string) *protocol.Error {
	condition := protocol.ContextError(ctx.Err())
	if condition == nil || failure != nil && failure.Code != condition.Code {
		return failure
	}
	condition = foregroundWaitFailure(ctx, nil, activity)
	message := fmt.Sprintf("Cannot replace %q. %s This replacement did not request a stop.", command.Name, condition.Message)
	diagnostic := foregroundSelectionError(command, condition.Code, message)
	condition.Message, condition.Details = diagnostic.Message, diagnostic.Details
	condition.Details["effects"] = "none"
	if previous != "" {
		condition.Details["facts"] = map[string]any{"previous_id": previous}
	}
	return condition
}

func (s Store) stopForegroundPredecessor(ctx context.Context, previous Record, portStore ports.Store, assignments []ports.Assignment) (bool, *protocol.Error) {
	if ctx.Err() != nil {
		return false, protocol.ContextError(ctx.Err())
	}
	if previous.State != "interrupted" {
		owner := ports.RunOwner{Kind: previous.Mode, Command: previous.Command, ExecutionID: previous.ID}
		if condition := portStore.CheckPrepared(ctx, assignments, owner); condition != nil {
			if condition.Code != "port_in_use" {
				return false, condition
			}
			// The selected controller may have lost its port claim during
			// preflight. Only revisit the execution already selected.
			current, err := s.Status(ctx, previous.ID)
			if err != nil || current.State != "interrupted" {
				return false, condition
			}
			previous = current
		}
	}
	if previous.State == "interrupted" {
		result, failure, handled := s.recoverLostExecution(ctx, previous, func(owns func(int) bool) *protocol.Error {
			return portStore.CheckRecoveredPredecessor(ctx, assignments, owns)
		})
		if !handled {
			return false, foregroundCleanupBlocked(previous, "stop_previous")
		}
		return result.Changed, failure
	}
	stopped, err := s.stop(ctx, previous)
	if err != nil || stopped.Item.Cleanup.State != "complete" {
		if stopped.Item.ID != "" {
			previous = stopped.Item
		}
		condition := foregroundCleanupBlocked(previous, "stop_previous")
		if canceled := protocol.ContextError(ctx.Err()); canceled != nil {
			condition.ExitCode = canceled.ExitCode
		}
		return false, condition
	}
	return stopped.Changed, nil
}

func foregroundOutage(err *protocol.Error, record Record) *protocol.Error {
	state := "not_started"
	message := "Previous execution stopped. The replacement did not start."
	if err.Details["effects"] == "unknown" || err.Code == "process_cleanup_incomplete" || err.Code == "launch_outcome_unknown" {
		state = "unknown"
		message = "Previous execution stopped. The replacement outcome is unknown."
		protocol.WithEffects(err, "unknown")
	}
	err.Message = message + " " + err.Message
	action := protocol.LocalAction([]string{"devtools", "process", "status", record.ID}, nil, "Inspect the replacement execution.", "read")
	err = protocol.WithOutcomes(err, "partial",
		map[string]any{"name": "Previous execution", "id": record.Previous, "state": "stopped"},
		map[string]any{"name": "Replacement", "id": record.ID, "state": state},
	)
	remedy := action.Remedy(protocol.InvocationContext{IsolatedRoot: record.IsolatedRoot})
	remedies, _ := err.Details["remedies"].([]protocol.Remedy)
	err.Details["remedies"] = append([]protocol.Remedy{remedy}, remedies...)
	err.Details["facts"].(map[string]any)["previous_id"] = record.Previous
	err.Details["facts"].(map[string]any)["outage"] = true
	err.Details["retry"] = "inspect_first"
	return err
}
