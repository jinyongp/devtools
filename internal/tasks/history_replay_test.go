package tasks

import (
	"context"
	"strconv"
	"testing"

	"github.com/jinyongp/devtools/internal/progress"
)

func TestHistoryReplayMatchesEveryCommitAndExport(t *testing.T) {
	s, w, task, _ := currentFixture(t)
	call(t, s, "workstream.edited", w, editBody(Object{"op": "task.update", "id": task, "value": Object{"description": "updated"}}))
	call(t, s, "task.add", "", Object{"title": "unrelated"})
	ctx := context.Background()
	full, e := s.Read(ctx)
	if e != nil {
		t.Fatal(e)
	}
	for n := 1; n <= full.Revision; n++ {
		want, before := full.AtRevision(n)
		actual, after := s.readRevision(ctx, n)
		if before != nil {
			if after == nil || before.Code != after.Code {
				t.Fatalf("revision %d: %v", n, after)
			}
		} else if after != nil || !sameJSON(want.Items, actual.Items) || !sameJSON(want.Tracking, actual.Tracking) {
			t.Fatalf("revision %d: %v", n, after)
		}
	}
	page, e := s.Query(ctx, Query{Command: "workstream export", Target: w})
	if e != nil {
		t.Fatal(e)
	}
	history := page["history"].([]Event)
	if len(history) == 0 || history[len(history)-1].Action != "workstream.edited" {
		t.Fatal("missing edit or unrelated event")
	}
	for _, cmd := range []string{"history", "workstream export", "checkpoint list", "list"} {
		stop, cancel := context.WithCancel(ctx)
		stop = progress.WithTimingObserver(stop, func(timing progress.Timing) {
			if timing.Stage == "task.decode" {
				cancel()
			}
		})
		_, e := s.Query(stop, Query{Command: cmd, Target: w, Options: map[string]string{"limit": strconv.Itoa(5)}})
		cancel()
		if e == nil || e.ExitCode != 130 {
			t.Fatal("ignored cancellation", cmd, e)
		}
	}
}
