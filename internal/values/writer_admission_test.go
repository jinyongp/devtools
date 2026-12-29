package values

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/protocol"
)

func TestWriterAdmissionWaitDoesNotHoldMaintenance(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s := ModernStore{Directory: filepath.Join(privateTempDir(t), "profiles"), Profile: "app"}
	paused, ready, resume := pauseCommit(t, s)
	v := "first"
	c := Change{Action: "variable.set", Key: "A", Value: &v}
	other := Change{Action: "variable.set", Key: "B", Value: &v}
	seen, e := s.Observe(ctx, "")
	if e != nil {
		t.Fatal(e)
	}
	done := make(chan *protocol.Error, 2)
	go func() { _, e := paused.Mutate(ctx, c, seen); done <- e }()
	awaitPrepared(t, ready)
	go func() { _, e := s.Mutate(ctx, other, seen); done <- e }()
	b := s
	b.Profile = "other"
	if _, e := b.Mutate(ctx, c, nil); e != nil {
		resume()
		t.Fatal("unrelated profile blocked", e)
	}
	resume()
	for range 2 {
		if e := <-done; e != nil {
			t.Fatal(e)
		}
	}
	if state, e := s.Read(ctx); e != nil || len(state.Keys) != 2 {
		t.Fatal("lost edit", e)
	}
}
