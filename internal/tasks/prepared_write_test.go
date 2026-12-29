package tasks

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
)

func TestIndependentWritesPrepareConcurrently(t *testing.T) {
	s := fixture(t)
	call(t, s, "task.add", "", Object{"title": "first"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const writers = 8
	arrived := make(chan struct{}, writers)
	proceed := make(chan struct{})
	results := make(chan *protocol.Error, writers)
	for i := 0; i < writers; i++ {
		go func() {
			var once sync.Once
			worker := progress.WithTimingObserver(ctx, func(timing progress.Timing) {
				if timing.Stage == "task.prepare" {
					once.Do(func() {
						arrived <- struct{}{}
						select {
						case <-proceed:
						case <-ctx.Done():
						}
					})
				}
			})
			_, e := s.Execute(worker, Request{Action: "task.add", Body: Object{"title": "independent"}, Options: map[string]string{"request-id": ID()}})
			results <- e
		}()
	}
	for i := 0; i < writers; i++ {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("preparation serialized")
		}
	}
	// A third author may publish while both candidates are stopped.
	_, e := s.Execute(ctx, Request{Action: "task.add", Body: Object{"title": "other"}, Options: map[string]string{"request-id": ID()}})
	if e != nil {
		t.Fatal(e)
	}
	close(proceed)
	for i := 0; i < writers; i++ {
		if e := <-results; e != nil {
			t.Fatal(e)
		}
	}
	state, e := s.Read(ctx)
	if e != nil || len(state.Items) != writers+2 {
		t.Fatal("lost independent edit", e)
	}
}

func TestRepreparePreservesIdentityAndReplay(t *testing.T) {
	s := fixture(t)
	call(t, s, "task.add", "", Object{"title": "seed"})
	ctx := context.Background()
	r := Request{Action: "task.add", Body: Object{"title": "delayed"}, Options: map[string]string{"request-id": ID()}, allocations: map[int]string{}}
	first := s.prepareWrite(ctx, r)
	if first == nil || !first.ready || first.condition != nil {
		t.Fatal("candidate missing")
	}
	id := str(first.result, "target_id")
	call(t, s, "task.add", "", Object{"title": "first"})
	info, e := s.resolveStorage()
	if e != nil {
		t.Fatal(e)
	}
	if valid, changed := first.refresh(ctx, info); !valid || !changed || first.ready {
		t.Fatal("did not incorporate new tail")
	}
	second := prepareOn(ctx, r, first.base)
	if id == "" || second == nil || str(second.result, "target_id") != id {
		t.Fatal("allocation changed")
	}
	got, e := s.publish(ctx, r, Find(r.Action), false, maintenance.ProfileWrite, second, 1)
	if e != nil || str(objectValue(got["item"]), "id") != id {
		t.Fatal(e, got)
	}
	again, e := s.Execute(ctx, r)
	if e != nil || again["replayed"] != true || num(got, "revision") != num(again, "revision") {
		t.Fatal(e, again)
	}
	r.Body["title"] = "changed"
	if _, e := s.Execute(ctx, r); e == nil || e.Code != "request_conflict" {
		t.Fatal(e)
	}
}
