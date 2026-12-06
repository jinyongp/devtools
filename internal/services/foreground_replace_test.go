package services

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/tasks"
)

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
