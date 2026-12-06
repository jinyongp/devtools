package services

import (
	"context"
	"sync"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
)

// ForegroundReplacement freezes the target before prompts or input preparation.
// A non-nil selection with no predecessor permits a cold start only.
type ForegroundReplacement struct {
	previous string
}

func (s Store) ObserveForegroundReplacement(ctx context.Context, command execution.Command) (*ForegroundReplacement, *protocol.Error) {
	defer progress.Begin(ctx, "Finding the execution to replace")()
	previous, failure := s.foregroundPredecessor(ctx, command, "")
	if failure != nil {
		return nil, failure
	}
	return &ForegroundReplacement{previous: previous.ID}, nil
}

func (s Store) foregroundPredecessor(ctx context.Context, command execution.Command, pinned string) (Record, *protocol.Error) {
	records, err := s.singletonRecords(ctx, command.Project.Profile, command.Project.Root, command.Name)
	if err != nil {
		return Record{}, err
	}
	if ctx.Err() != nil {
		return Record{}, protocol.ContextError(ctx.Err())
	}
	var previous, interrupted Record
	for _, candidate := range records {
		if candidate.EndedAt != nil {
			continue
		}
		if candidate.State == "interrupted" {
			// A lost controller with a released lease is no longer a live contender.
			interrupted = candidate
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
			if ended.EndedAt == nil || ended.Cleanup.State != "complete" || !s.leaseFree(ctx, ended.ID) {
				return Record{}, cleanupUnknown(ended)
			}
			return ended, nil
		}
		if interrupted.ID != "" {
			return Record{}, cleanupUnknown(interrupted)
		}
		return previous, nil
	}
	if !previous.Control.Stop || previous.Cleanup.Scope != ownedScope() || previous.StartedAt == nil {
		return Record{}, cleanupUnknown(previous)
	}
	if previous.Profile != command.Project.Profile || previous.Directory != command.Project.Root || previous.Command != command.Name || previous.IsolatedRoot != s.IsolatedRoot || previous.Instance == "" {
		return Record{}, foregroundSelectionError(command, "execution_scope_mismatch", "The running execution could not be verified in this project's scope.")
	}
	return previous, nil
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

// lockForegroundLaunch joins the same admission order as Apply without a
// request receipt. The process controller releases it once startup is recorded.
func (s Store) lockForegroundLaunch(ctx context.Context, command execution.Command) (func(), *protocol.Error) {
	defer progress.Begin(ctx, "Waiting to start the service")()
	operations, err := s.lockOperations(ctx)
	if err != nil {
		return nil, err
	}
	singleton, err := s.lockSingleton(ctx, singletonIdentity(command.Project.Profile, command.Project.Root, command.Name))
	if err != nil {
		operations()
		return nil, err
	}
	return sync.OnceFunc(func() {
		singleton()
		operations()
	}), nil
}

func (s Store) recheckForegroundReplacement(ctx context.Context, prepared execution.Prepared, selection *ForegroundReplacement) (Record, *protocol.Error) {
	command := prepared.Command
	previous, err := s.foregroundPredecessor(ctx, command, selection.previous)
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

func (s Store) stopForegroundPredecessor(ctx context.Context, previous Record) (bool, *protocol.Error) {
	if ctx.Err() != nil {
		return false, protocol.ContextError(ctx.Err())
	}
	stopped, err := s.stop(ctx, previous)
	if err != nil || stopped.Item.Cleanup.State != "complete" {
		if stopped.Item.ID != "" {
			previous = stopped.Item
		}
		condition := cleanupUnknown(previous)
		condition.Message = "Could not verify that the previous execution finished cleanup. The replacement did not start."
		condition.Details["phase"] = "stop_previous"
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
