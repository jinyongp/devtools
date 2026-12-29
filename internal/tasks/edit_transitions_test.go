package tasks

import (
	"testing"
)

func TestScopedCancellationFreezesMembershipAndOwnership(t *testing.T) {
	s, w, a, _ := currentFixture(t)
	before := readEditState(t, s)
	call(t, s, "task.add", "", Object{"title": "extra", "workstream_id": w})
	for _, stage := range []string{"addition", "release"} {
		if _, e := scoped(s, before, "workstream.cancel", w, Object{"reason": "stop"}); e == nil || e.Code != "revision_conflict" {
			t.Fatal(stage, e)
		}
		after := readEditState(t, s)
		if after.Items[a].State != "open" || after.Items[w].State != "active" {
			t.Fatal("partial cancellation")
		}
		if stage == "addition" {
			before = after
			claim := call(t, s, "run.claimed", a, Object{})
			run := readEditState(t, s).Current(a)
			if _, e := scoped(s, before, "task.cancel", a, Object{"reason": "stop"}); e == nil {
				t.Fatal("canceled current owner")
			}
			if _, e := scoped(s, before, "workstream.cancel", w, Object{"reason": "stop"}); e == nil {
				t.Fatal("canceled claimed member")
			}
			call(t, s, "run.released", run.ID, Object{}, "context", str(claim, "context"))
		}
	}
	if _, e := scoped(s, readEditState(t, s), "workstream.cancel", w, Object{"reason": "reviewed"}); e != nil {
		t.Fatal(e)
	}
}

func TestScopedHoldAndCloseIgnoreUnrelatedProgress(t *testing.T) {
	s, w, task, v := currentFixture(t)
	other := itemID(call(t, s, "task.add", "", Object{"title": "other"}))
	claim := call(t, s, "run.claimed", other, Object{})
	run := readEditState(t, s).Current(other)
	progress := func() {
		call(t, s, "run.checkpointed", run.ID, Object{"summary": "moving"}, "context", str(claim, "context"))
	}
	before := readEditState(t, s)
	progress()
	if _, e := scoped(s, before, "task.hold", task, Object{"reason": "wait"}); e != nil {
		t.Fatal(e)
	}
	call(t, s, "task.unhold", task, Object{})
	token := str(call(t, s, "run.claimed", task, Object{}), "context")
	recordPass(t, s, v, token)
	call(t, s, "task.completed", task, Object{"summary": "done"}, "context", token)
	before = readEditState(t, s)
	progress()
	if _, e := scoped(s, before, "workstream.close", w, Object{}); e != nil {
		t.Fatal(e)
	}
}
