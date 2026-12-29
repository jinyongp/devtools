package tasks

import "testing"

func TestItemForkMatchesFullProjection(t *testing.T) {
	s, w, a, b := assessmentFixture(t)
	applyTestEvent(s, "task.depends", b, Object{"depends_on": []string{a}})
	finishTestTask(s, a)
	finishTestTask(s, b)
	applyTestEvent(s, "workstream.close", w, Object{})
	other := ID()
	applyTestEvent(s, "workstream.create", other, Object{"title": "independent"})
	parents := []string{w}
	for n := 0; n < 10; n++ {
		id := ID()
		applyTestEvent(s, "workstream.create", id, Object{"title": "consumer"})
		applyTestEvent(s, "workstream.depends", id, Object{"depends_on": parents})
		applyTestEvent(s, "workstream.close", id, Object{})
		parents = []string{parents[len(parents)-1], id}
	}
	for _, op := range []Object{
		{"op": "task.update", "id": a, "value": Object{"title": "new"}},
		{"op": "task.move", "id": a, "after_id": b},
		{"op": "task.remove", "id": a},
		{"op": "workstream.update", "value": Object{"description": "new"}},
		{"op": "task.depends.set", "id": b, "depends_on": []string{}},
	} {
		source := s.clone()
		x, e := EvaluateEdit(s, w, editBody(op), nil)
		if e != nil {
			t.Fatal(e)
		}
		if x.Candidate.Items[other] != s.Items[other] || !sameJSON(source.Items, s.Items) || !sameJSON(source.Tracking, s.Tracking) {
			t.Fatal("fork isolation", op)
		}
		if !sameJSON(DefinitionChanges(source, x.Candidate), DefinitionChanges(s, x.Candidate, w)) {
			t.Fatal("scope", op)
		}
		events := []Event{x.Event}
		before := s.beforeAppend(events)
		applyTestEvent(s, x.Event.Action, w, x.Event.Data)
		if !sameJSON(changedItemIDs(before, s), changedItemIDs(source, s)) {
			t.Fatal("receipt", op)
		}
		s = source
	}
	events := []Event{{Action: "task.update", Target: a}}
	if testing.AllocsPerRun(5, func() { s.beforeAppend(events) }) >= testing.AllocsPerRun(5, func() { s.clone() }) {
		t.Fatal("unrelated history copied")
	}
}
