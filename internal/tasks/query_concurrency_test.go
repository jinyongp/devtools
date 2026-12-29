package tasks

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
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
