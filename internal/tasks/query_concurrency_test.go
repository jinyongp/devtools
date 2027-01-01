package tasks

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
)

func TestQueriesAndPreviewDoNotPinStorageAfterDecode(t *testing.T) {
	for _, cmd := range []string{"list", "history", "context", "preview"} {
		t.Run(cmd, func(t *testing.T) {
			s, w, task, _ := currentFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			old, e := s.ReadCurrent(ctx)
			if e != nil {
				t.Fatal(e)
			}
			var saved Object
			writerCtx := ctx
			ctx = progress.WithTimingObserver(ctx, func(timing progress.Timing) {
				if timing.Stage != "task.decode" || saved != nil {
					return
				}
				out, condition := s.Execute(writerCtx, Request{Action: "task.add", Body: Object{"title": "Later"}, Options: map[string]string{"request-id": ID()}})
				if condition != nil {
					t.Fatal(condition)
				}
				saved = out
			})
			var result Object
			if cmd == "preview" {
				result, e = s.Execute(ctx, Request{Action: "workstream.edited", Target: w, Body: editBody(Object{"op": "task.update", "id": task, "value": Object{"title": "Preview"}}), Options: map[string]string{"if-revision": fmt.Sprint(old.Revision), "dry-run": "true"}})
			} else {
				q := Query{Command: cmd, Options: map[string]string{"limit": "1"}}
				if cmd == "context" {
					q.Target = task
				}
				result, e = s.Query(ctx, q)
			}
			if e != nil || saved == nil || num(result, "revision") != old.Revision || num(saved, "revision") <= old.Revision {
				t.Fatalf("unfrozen or blocked query: %v", e)
			}
		})
	}
}

// The reader stops between two WAL reads, while most of the history is still
// undecoded. Every other request must finish before the reader continues.
func TestPausedLargeHistoryLetsOtherRequestsFinish(t *testing.T) {
	s, task, revision, _ := benchmarkV3HistoryStore(t, 100_000)
	root := filepath.Dir(s.Directory)
	reader := Store{Directory: s.Directory, Profile: "reader"}
	call(t, reader, "task.add", "", Object{"title": "readable"})
	writer := values.Store{Directory: filepath.Join(root, "profiles"), Profile: "writer"}
	for i, tc := range []struct {
		name string
		stop error
		exit int
	}{{"resumed", nil, 0}, {"canceled", context.Canceled, 130}, {"expired", context.DeadlineExceeded, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			paused := &stoppableContext{Context: ctx}
			decoded, reads := false, 0
			query := progress.WithTimingObserver(paused, func(timing progress.Timing) {
				decoded = decoded || timing.Stage == "task.decode"
				if !decoded || timing.Stage != "profile.read.held" {
					return
				}
				if reads++; reads != 4 {
					return
				}
				// Only the other requests have a limit. The history takes its time.
				others, done := context.WithTimeout(t.Context(), 20*time.Second)
				defer done()
				if _, e := s.Execute(others, Request{Action: "task.add", Body: Object{"title": "independent"}, Options: map[string]string{"request-id": ID()}}); e != nil {
					t.Error("same profile write waited", e)
				}
				if _, e := writer.Update(others, func(state *values.State) (bool, *protocol.Error) {
					_, e := state.Set(values.Variable, "SAVED", "", tc.name)
					return true, e
				}); e != nil {
					t.Error("other profile write waited", e)
				}
				if out, e := reader.Query(others, Query{Command: "list"}); e != nil || len(out["items"].([]any)) != 1 {
					t.Error("other profile query waited", e)
				}
				if tc.stop != nil {
					paused.err = tc.stop
					stop()
				}
			})
			out, e := s.Query(query, Query{Command: "history", Target: task, Options: map[string]string{"limit": "5"}})
			if reads < 4 {
				t.Fatal("history finished before the pause", reads)
			}
			if tc.stop != nil {
				if e == nil || e.ExitCode != tc.exit || out != nil {
					t.Fatal("stopped history reported a result", e)
				}
			} else if e != nil || num(out, "revision") != revision || len(out["items"].([]any)) != 5 {
				t.Fatalf("history left its observed revision: %#v", e)
			}
			current, e := s.ReadCurrent(t.Context())
			if e != nil || current.Revision != revision+i+1 {
				t.Fatal("independent write was lost", e)
			}
			state, e := writer.Read(t.Context())
			if e != nil {
				t.Fatal(e)
			}
			if value, _, e := state.GetVariable("SAVED", ""); e != nil || value != tc.name {
				t.Fatal("value write was lost", e)
			}
		})
	}
}

// A deadline is reported at a chosen read instead of depending on wall time.
type stoppableContext struct {
	context.Context
	err error
}

func (c *stoppableContext) Err() error {
	if c.err != nil {
		return c.err
	}
	return c.Context.Err()
}
