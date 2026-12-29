package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestHistoryPagesPreserveFiltersOrderAndFrozenData(t *testing.T) {
	s := fixture(t)
	ctx := context.Background()
	task := itemID(call(t, s, "task.add", "", Object{"title": "one"}))
	claim := call(t, s, "run.claimed", task, Object{})
	run := runID(claim)
	for i := 0; i < 35; i++ {
		call(t, s, "run.checkpointed", run, Object{"summary": strconv.Itoa(i)}, "context", str(claim, "context"))
	}
	for _, limit := range []int{1, 5, 32, 33, 200} {
		q := Query{Command: "history", Target: task, Options: map[string]string{"action": "run.checkpointed", "query": "CHECK", "limit": strconv.Itoa(limit)}}
		if limit == 33 {
			q.Command = "checkpoint list"
			q.Target = run
			q.Options["kind"] = "run.checkpointed"
			q.Options["order"] = "asc"
		}
		old, e := s.Read(ctx)
		if e != nil {
			t.Fatal(e)
		}
		expected := []any{}
		for _, ev := range old.Events {
			if ev.Target == task {
				expected = append(expected, ev)
			}
		}
		expected, e = filterNavigation(q, expected)
		if e != nil || len(expected) < 35 {
			t.Fatal("bad control", e, len(expected))
		}
		got := []any{}
		for {
			page, e := s.Query(ctx, q)
			if e != nil || num(page, "revision") != old.Revision {
				t.Fatal("unstable page", limit, e)
			}
			got = append(got, page["items"].([]any)...)
			token := str(page, "next_cursor")
			if token == "" {
				break
			}
			if q.Options["cursor"] == "" {
				call(t, s, "run.checkpointed", run, Object{"summary": "later"}, "context", str(claim, "context"))
			}
			q.Options["cursor"] = token
			q.Options["limit"] = "13"
		}
		// Decode both wire shapes to compare first-page events and cached maps.
		raw, _ := json.Marshal(got)
		var normalized []Event
		if err := json.Unmarshal(raw, &normalized); err != nil || !sameJSON(expected, normalized) {
			t.Fatal("unmatched history page", limit, len(got), err)
		}
	}
}

func TestQueryCacheCancellationRemovesStagedChunks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := privateTempDir(t)
	err := streamQueryCache(ctx, filepath.Join(dir, ID()+".json"), "profile", Snapshot{Expires: time.Now().Add(time.Minute)}, 66, func(i, j int) ([]any, error) {
		cancel()
		return make([]any, j-i), nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal("canceled cache published", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatal("orphan cache file", entries, err)
	}
}
