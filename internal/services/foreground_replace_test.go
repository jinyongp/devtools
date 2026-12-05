package services

import (
	"context"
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
	publish := func() (string, func()) {
		t.Helper()
		now := time.Now().UTC()
		record := Record{ID: tasks.ID(), Profile: command.Project.Profile, Directory: command.Project.Root, Command: command.Name,
			Mode: "foreground", Instance: "00000000000000000000000000000001", CreatedAt: now, StartedAt: &now, State: "running", Cleanup: initialCleanup()}
		lease, condition := store.prepareLaunchContext(ctx, record)
		if condition != nil {
			t.Fatal(condition)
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
	previous, endPrevious := publish()
	selection, condition := store.ObserveForegroundReplacement(ctx, command)
	if condition != nil || selection.previous != previous {
		t.Fatal("did not observe the predecessor", condition)
	}
	endPrevious()
	successor, _ := publish()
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
