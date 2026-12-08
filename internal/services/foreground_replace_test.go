package services

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

func TestCanceledBeforeSupervisorStartIsAReplayableTerminalResult(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	r := Record{ID: tasks.ID(), Profile: "app", Directory: privateTempDir(t), Command: "web", Mode: "managed", State: "starting", CreatedAt: time.Now().UTC()}
	lease, condition := store.prepareLaunchContext(t.Context(), r)
	if condition != nil {
		t.Fatal(condition)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, condition := store.finishUnspawned(ctx, lease, r, "canceled_before_supervisor_start"); condition != nil {
		t.Fatal(condition)
	}
	retry, condition := store.start(t.Context(), Request{Action: "start", RequestID: r.ID}, "")
	if condition != nil || retry.Item.ID != r.ID || retry.Item.StartedAt != nil || retry.Item.EndedAt == nil ||
		retry.Item.Cleanup.State != "complete" || !store.leaseFree(t.Context(), r.ID) {
		t.Fatalf("unexpected replay of unspawned execution: %+v, %v", retry.Item, condition)
	}
	if canceled := launchResultFailure("start", retry); canceled == nil || canceled.Code != "canceled" || canceled.ExitCode != 130 {
		t.Fatalf("retry did not replay the cancellation: %v", canceled)
	}
	// An existing launcher can report cancellation after admitting input.
	// Replaying that durable result still uses the established failure code.
	retry.Item.Reason = "launch_canceled"
	retry.Item.LaunchPhase = "admitted"
	if failed := launchResultFailure("restart", retry); failed == nil || failed.Code != "execution_failed" || failed.ExitCode != 126 {
		t.Fatalf("launcher failure changed on replay: %v", failed)
	}
}

func TestSpawnedProcessDoesNotWaitIndefinitelyToPublishRunningState(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	r := Record{ID: tasks.ID(), Profile: "app", Directory: privateTempDir(t), Command: "fixture", Mode: "foreground", State: "starting", CreatedAt: time.Now().UTC()}
	lease, condition := store.prepareLaunchContext(t.Context(), r)
	if condition != nil {
		t.Fatal(condition)
	}
	defer lease.unlockClose()
	controller, err := store.newController(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	defer controller.close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	release, err := maintenance.LockExclusive(t.Context(), filepath.Join(store.Data, ".retained-bodies.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	done := make(chan *protocol.Error, 1)
	go func() {
		_, condition := controller.run(controller.ctx, []string{executable, "-test.run=^$"}, r.Directory, os.Environ(), nil, io.Discard, io.Discard)
		done <- condition
	}()
	select {
	case condition := <-done:
		if condition == nil || condition.Code != "deadline_exceeded" || condition.Details["effects"] != "partial" {
			t.Fatalf("startup publication returned %#v", condition)
		}
	case <-time.After(executionFinalizeTimeout + 5*time.Second):
		controller.cancel()
		t.Fatal("running record publication crossed its storage budget")
	}
}

func TestForegroundReplacementDoesNotRetargetAnInterveningSuccessor(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := execution.Command{Project: project.Context{Profile: "app", Root: privateTempDir(t)}, Name: "web"}
	previous, endPrevious := publishReplacementExecution(t, ctx, store, command, true)
	selection, condition := store.ObserveForegroundReplacement(ctx, command)
	if condition != nil || selection.previous != previous {
		t.Fatal("did not observe the predecessor", condition)
	}
	endPrevious()
	successor, _ := publishReplacementExecution(t, ctx, store, command, true)
	release, condition := store.lockForegroundLaunch(ctx, command)
	if condition != nil {
		t.Fatal(condition)
	}
	defer release()
	if elected, condition := store.recheckForegroundReplacement(ctx, execution.Prepared{Command: command}, selection); condition == nil || condition.Code != "process_conflict" || elected.ID != "" {
		t.Fatalf("stale selection elected %q with %v", elected.ID, condition)
	}
	record, condition := store.Status(ctx, successor)
	if condition != nil || record.State != "running" || !record.Control.Stop {
		t.Fatal("successor lost control", condition)
	}
}

func TestReplacementIgnoresRetainedBodiesOutsideItsExecution(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	command := execution.Command{Project: project.Context{Profile: "app", Root: privateTempDir(t)}, Name: "web"}
	_, finish := publishReplacementExecution(t, t.Context(), store, command, true)
	finish()
	other := command
	other.Name = "worker"
	publishReplacementExecution(t, t.Context(), store, other, false)
	release, err := maintenance.LockExclusive(t.Context(), filepath.Join(store.Data, ".retained-bodies.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	selection, condition := store.ObserveForegroundReplacement(ctx, command)
	if condition != nil || selection == nil || selection.previous != "" {
		t.Fatalf("unrelated or completed executions blocked a cold replacement: %+v %v", selection, condition)
	}
	if _, condition := store.recheckForegroundReplacement(ctx, execution.Prepared{Command: command}, selection); condition != nil {
		t.Fatal(condition)
	}
}

func TestReplacementVerificationTimeoutIdentifiesThePinnedExecution(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	command := execution.Command{Project: project.Context{Profile: "app", Root: privateTempDir(t)}, Name: "web"}
	id, _ := publishReplacementExecution(t, t.Context(), store, command, true)
	selection, condition := store.ObserveForegroundReplacement(t.Context(), command)
	if condition != nil || selection == nil || selection.previous != id {
		t.Fatal(selection, condition)
	}
	release, err := maintenance.LockExclusive(t.Context(), filepath.Join(store.Data, ".retained-bodies.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	_, condition = store.recheckForegroundReplacement(ctx, execution.Prepared{Command: command}, selection)
	if condition == nil || condition.Code != "deadline_exceeded" || condition.Details["effects"] != "none" || condition.Details["remedies"] == nil {
		t.Fatalf("missing timeout diagnosis: %#v", condition)
	}
	if condition.Details["facts"].(map[string]any)["previous_id"] != id {
		t.Fatal(condition.Details)
	}
}

func TestForegroundReplacementSelectsLiveExecutionAlongsideLostController(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := execution.Command{Project: project.Context{Profile: "app", Root: privateTempDir(t)}, Name: "web"}
	lost, _ := publishReplacementExecution(t, ctx, store, command, false)
	if selection, condition := store.ObserveForegroundReplacement(ctx, command); selection != nil || condition == nil || condition.Code != "process_cleanup_unknown" || condition.Details["effects"] != "none" {
		t.Fatalf("lost controller needs a cleanup diagnosis, got %v, %v", selection, condition)
	}
	if _, condition := store.recheckForegroundReplacement(ctx, execution.Prepared{Command: command}, &ForegroundReplacement{previous: lost}); condition == nil || condition.Details["effects"] != "unknown" {
		t.Fatalf("a lost pinned controller must allow for effects already applied during preparation: %v", condition)
	}
	live, endLive := publishReplacementExecution(t, ctx, store, command, true)
	selection, condition := store.ObserveForegroundReplacement(ctx, command)
	if condition != nil || selection == nil || selection.previous != live {
		t.Fatalf("did not choose the controllable execution %s: %v, %v", live, selection, condition)
	}
	previous, condition := store.recheckForegroundReplacement(ctx, execution.Prepared{Command: command}, selection)
	if condition != nil || previous.ID != live {
		t.Fatalf("recheck did not preserve the selected execution: %q, %v", previous.ID, condition)
	}
	interrupted, condition := store.Status(ctx, lost)
	if condition != nil || interrupted.State != "interrupted" || interrupted.EndedAt != nil || interrupted.Cleanup.State != "unknown" {
		t.Fatalf("lost execution status changed: %#v, %v", interrupted, condition)
	}
	endLive()
	release, condition := store.lockForegroundLaunch(ctx, command)
	if condition != nil {
		t.Fatal(condition)
	}
	defer release()
	previous, condition = store.recheckForegroundReplacement(ctx, execution.Prepared{Command: command}, selection)
	if condition != nil || previous.ID != live || previous.EndedAt == nil || previous.Cleanup.State != "complete" {
		t.Fatalf("unrelated lost controller blocked verified predecessor cleanup: %#v, %v", previous, condition)
	}
}

func TestForegroundReplacementDefersCompletedHistoryUntilRecoveryIsNeeded(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	ctx := t.Context()
	command := execution.Command{Project: project.Context{Profile: "app", Root: privateTempDir(t)}, Name: "web"}
	lostID, _ := publishReplacementExecution(t, ctx, store, command, false)
	lost, condition := store.read(lostID)
	if condition != nil {
		t.Fatal(condition)
	}
	now := time.Now().UTC()
	lost.EndedAt, lost.State, lost.Reason = &now, "interrupted", "supervisor_lost"
	if err := writePrivateContext(ctx, store.path(lost.ID, "record.json"), lost); err != nil {
		t.Fatal(err)
	}
	revived := lost
	revived.EndedAt, revived.State = nil, "running"
	if err := store.RestoreRecord(ctx, revived); err == nil {
		t.Fatal("a completed ID was allowed to become a live execution")
	}
	liveID, endLive := publishReplacementExecution(t, ctx, store, command, true)
	chosen, condition := store.ObserveForegroundReplacement(ctx, command)
	if condition != nil || chosen == nil || chosen.previous != liveID {
		t.Fatalf("expected live execution %q: %v, %v", liveID, chosen, condition)
	}
	index, valid := store.readSingletonIndex()
	if !valid || !index.DeferredHistory {
		t.Fatalf("did not defer terminal history: %#v", index)
	}
	endLive()
	chosen, condition = store.ObserveForegroundReplacement(ctx, command)
	if chosen != nil || condition == nil || condition.Code != "process_cleanup_unknown" {
		t.Fatalf("interrupted execution was overlooked: %v, %v", chosen, condition)
	}
	index, valid = store.readSingletonIndex()
	if !valid || index.DeferredHistory {
		t.Fatalf("recovery did not load deferred history: %#v", index)
	}
}

func TestForegroundReplacementCanRetryAfterControllerLostBeforeSpawn(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("process group recovery is unavailable on this platform")
	}
	store := Store{Data: privateTempDir(t)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := execution.Command{Project: project.Context{Profile: "app", Root: privateTempDir(t)}, Name: "web"}
	previous, _ := publishReplacementExecution(t, ctx, store, command, false)
	if err := tasks.WritePrivate(store.path(previous, applicationRecovery), recoveryRecord{Execution: previous, Complete: true}); err != nil {
		t.Fatal(err)
	}
	attempt := Record{ID: tasks.ID(), Profile: command.Project.Profile, Directory: command.Project.Root, Command: command.Name,
		Mode: "foreground", Previous: previous, CreatedAt: time.Now().UTC(), State: "starting", Cleanup: initialCleanup()}
	lease, condition := store.prepareLaunchContext(ctx, attempt)
	if condition != nil {
		t.Fatal(condition)
	}
	if err := lease.unlockClose(); err != nil {
		t.Fatal(err)
	}
	selection, condition := store.ObserveForegroundReplacement(ctx, command)
	if condition != nil || selection == nil || selection.previous != previous {
		t.Fatalf("unstarted replacement blocked retry: %v, %v", selection, condition)
	}
	// A crash after entering spawn is ambiguous until a native group is
	// recorded, so the same retry must pause instead of ignoring it.
	if err := tasks.WritePrivate(store.path(attempt.ID, applicationRecovery), recoveryRecord{Execution: attempt.ID}); err != nil {
		t.Fatal(err)
	}
	selection, condition = store.ObserveForegroundReplacement(ctx, command)
	if selection != nil || condition == nil || condition.Code != "process_conflict" {
		t.Fatalf("unverified replacement was ignored: %v, %v", selection, condition)
	}
}

func TestStatusObservesCleanupCommittedAfterReadingExecution(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := execution.Command{Project: project.Context{Profile: "app", Root: privateTempDir(t)}, Name: "web"}
	id, finish := publishReplacementExecution(t, ctx, store, command, true)
	stored, condition := store.read(id)
	if condition != nil || stored.EndedAt != nil {
		t.Fatal("could not read the execution before cleanup", condition)
	}
	finish()

	status, condition := store.statusRecord(ctx, stored)
	if condition != nil || status.State != "exited" || status.EndedAt == nil || status.Cleanup.State != "complete" {
		t.Fatalf("verified cleanup was reported as a lost controller: %s, %s, %v", status.State, status.Cleanup.State, condition)
	}
}

func publishReplacementExecution(t *testing.T, ctx context.Context, store Store, command execution.Command, controllable bool) (string, func()) {
	t.Helper()
	now := time.Now().UTC()
	record := Record{ID: tasks.ID(), Profile: command.Project.Profile, Directory: command.Project.Root, Command: command.Name,
		Mode: "foreground", Instance: "00000000000000000000000000000001", CreatedAt: now, StartedAt: &now, State: "running", Cleanup: initialCleanup()}
	lease, condition := store.prepareLaunchContext(ctx, record)
	if condition != nil {
		t.Fatal(condition)
	}
	if !controllable {
		if err := lease.unlockClose(); err != nil {
			t.Fatal(err)
		}
		return record.ID, nil
	}
	controller, err := store.newController(ctx, record)
	if err != nil {
		lease.unlockClose()
		t.Fatal(err)
	}
	closeExecution := sync.OnceFunc(func() {
		if err := controller.finish(0, nil, nil); err != nil {
			t.Error(err)
		}
		controller.close()
		lease.unlockClose()
	})
	t.Cleanup(closeExecution)
	return record.ID, closeExecution
}
