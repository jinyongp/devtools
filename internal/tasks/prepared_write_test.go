package tasks

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
)

func TestIndependentWritesPrepareConcurrently(t *testing.T) {
	s := fixture(t)
	call(t, s, "task.add", "", Object{"title": "first"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const writers = 2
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
