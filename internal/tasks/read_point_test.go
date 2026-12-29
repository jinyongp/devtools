package tasks

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/maintenance"
)

func TestReadPointClipsConcurrentAppendAndReleasesLocks(t *testing.T) {
	s := fixture(t)
	ctx := context.Background()
	call(t, s, "task.add", "", Object{"title": "first"})
	p, e := s.capturePoint(ctx, maintenance.ProfileQuery)
	if e != nil {
		t.Fatal(e)
	}
	release, free, err := maintenance.TryLockExclusive(ctx, s.path()+".lock")
	if err != nil || !free {
		t.Fatal("reader held profile after capture", err)
	}
	release()
	added := call(t, s, "task.add", "", Object{"title": "second"})
	for _, history := range []bool{true, false} {
		state, err := p.load(ctx, history)
		if err != nil || len(state.Items) != 1 || state.Revision != num(added, "previous_revision") {
			t.Fatal("mixed revisions", err)
		}
	}
	latest, errCondition := s.Read(ctx)
	if errCondition != nil || len(latest.Items) != 2 {
		t.Fatal(errCondition)
	}
}

func TestReadPointRefusesTruncationAndHonorsCancellation(t *testing.T) {
	s := fixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := 0; i < 5; i++ {
		call(t, s, "task.add", "", Object{"title": strings.Repeat("a", 100)})
	}
	p, e := s.capturePoint(ctx, maintenance.ProfileQuery)
	if e != nil {
		t.Fatal(e)
	}
	if err := os.Truncate(p.info.V3.WAL, p.wal.Size()-1); err != nil {
		t.Fatal(err)
	}
	if _, err := p.load(ctx, true); !errors.Is(err, errReadChanged) {
		t.Fatal("truncated file accepted", err)
	}
	cancel()
	if _, err := p.load(ctx, true); !errors.Is(err, context.Canceled) {
		t.Fatal("read ignored cancellation", err)
	}
}

func TestReadPointMatchesHeldReplay(t *testing.T) {
	s, _, task, _ := currentFixture(t)
	call(t, s, "run.claimed", task, Object{})
	ctx := context.Background()
	actual, err := s.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release, gateErr := maintenance.AcquireShared(ctx, maintenance.Root(s.Directory))
	if gateErr != nil {
		t.Fatal(gateErr)
	}
	defer release()
	expected, e := s.ReadHeld(ctx)
	if e != nil || !sameJSON(actual.Events, expected.Events) || !sameJSON(actual.Tracking, expected.Tracking) ||
		!sameJSON(actual.Runs, expected.Runs) || !sameJSON(actual.Items, expected.Items) {
		t.Fatal("different projection", e)
	}
}
