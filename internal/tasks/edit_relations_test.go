package tasks

import (
	"context"
	"testing"
)

func relationFixture(t *testing.T) (Store, string, string, string, string) {
	t.Helper()
	s := fixture(t)
	w := itemID(call(t, s, "workstream.create", "", Object{"title": "work"}))
	add := func() string { return itemID(call(t, s, "task.add", "", Object{"title": "step", "workstream_id": w})) }
	return s, w, add(), add(), add()
}

func TestScopedEdgesAndOrder(t *testing.T) {
	s, w, a, b, c := relationFixture(t)
	before := readEditState(t, s)
	for _, edge := range [][2]string{{a, b}, {b, c}} {
		if _, e := scoped(s, before, "task.depends", edge[0], Object{"depends_on": []string{edge[1]}}); e != nil {
			t.Fatal(e)
		}
	}
	for _, edge := range [][2]string{{b, a}, {c, a}, {a, c}} {
		if _, e := scoped(s, before, "task.depends", edge[0], Object{"depends_on": []string{edge[1]}}); e == nil {
			t.Fatal("bad edge", edge)
		}
	}
	if _, e := scoped(s, before, "workstream.edited", w, editBody(Object{"op": "task.remove", "id": b})); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	before = readEditState(t, s)
	call(t, s, "workstream.edited", w, editBody(Object{"op": "task.remove", "id": a}))
	if _, e := scoped(s, before, "workstream.edited", w, editBody(Object{"op": "task.move", "id": c, "before_id": a})); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	current := readEditState(t, s)
	full, e := s.Read(context.Background())
	if e != nil || !sameJSON(full.Items, current.Items) || !sameJSON(full.Tracking, current.Tracking) || topological(full.List("task")) == nil {
		t.Fatal("replay", e)
	}
}

func TestScopedAttachTracksBothOwners(t *testing.T) {
	s, w, a, _, _ := relationFixture(t)
	dest := itemID(call(t, s, "workstream.create", "", Object{"title": "other"}))
	before := readEditState(t, s)
	call(t, s, "task.attach", a, Object{"workstream_id": dest})
	if _, e := scoped(s, before, "task.detach", a, Object{}); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	current := readEditState(t, s)
	for _, id := range []string{w, dest} {
		if contains(current.definition(id).Order, a) != (id == dest) || contains(arr(objectValue(current.Items[id].Props["plan"]), "task_ids"), a) != (id == dest) {
			t.Fatal("membership", id)
		}
	}
}
