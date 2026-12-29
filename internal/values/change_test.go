package values

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/jinyongp/devtools/internal/protocol"
)

func TestTypedChangesSerializeOnlyAfterObservation(t *testing.T) {
	ctx := context.Background()
	s := ModernStore{Directory: filepath.Join(privateTempDir(t), "profiles"), Profile: "app"}
	for n := 0; n < 2; n++ {
		before, e := s.Observe(ctx, "")
		if e != nil {
			t.Fatal(e)
		}
		results := make(chan *protocol.Error, 8)
		for i := 0; i < 8; i++ {
			go func() {
				key := fmt.Sprintf("KEY_%d", i)
				v := fmt.Sprint(n)
				_, e := s.Mutate(ctx, Change{Action: "variable.set", Key: key, Value: &v}, before)
				results <- e
			}()
		}
		for range 8 {
			if e := <-results; e != nil {
				t.Fatal(e)
			}
		}
		after, e := s.Inspect(ctx, "")
		if e != nil || len(after.Items) != 8 {
			t.Fatal("lost key", e)
		}
		for _, i := range after.Items {
			if *i.Value != fmt.Sprint(n) {
				t.Fatal("unexpected value")
			}
		}
	}
}

func TestTypedChangeRechecksNoopAndEnvironment(t *testing.T) {
	ctx := context.Background()
	s := ModernStore{Directory: filepath.Join(privateTempDir(t), "profiles"), Profile: "app"}
	seed := "original"
	c := Change{Action: "variable.set", Key: "URL", Value: &seed}
	if _, e := s.Mutate(ctx, c, nil); e != nil {
		t.Fatal(e)
	}
	race := s
	race.beforeCommit = func() {
		if _, e := setPublic(ctx, s, "later"); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := race.Mutate(ctx, c, nil); e == nil || e.Code != "revision_conflict" {
		t.Fatal("stale no-op", e)
	}
	other := "another"
	race.beforeCommit = func() {
		if _, e := setPublic(ctx, s, "latest"); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := race.Mutate(ctx, Change{Action: "variable.set", Key: "OTHER", Value: &other}, nil); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Mutate(ctx, Change{Action: "env.create", Env: "dev"}, nil); e != nil {
		t.Fatal(e)
	}
	before, e := s.Observe(ctx, "dev")
	if e != nil {
		t.Fatal(e)
	}
	c.Env = "dev"
	if _, e := s.Mutate(ctx, c, before); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Mutate(ctx, Change{Action: "env.remove", Env: "dev"}, before); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
}
