package tasks

import (
	"context"
	"fmt"
	"github.com/jinyongp/devtools/internal/protocol"
	"testing"
)

func readEditState(t *testing.T, s Store) *State {
	t.Helper()
	v, e := s.ReadCurrent(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	return v
}

func scoped(s Store, v *State, action, id string, body Object) (Object, *protocol.Error) {
	return s.Execute(context.Background(), Request{Action: action, Target: id, Body: body, Options: map[string]string{"request-id": ID(), "if-match": v.editTokenAt(id, v.Revision)}})
}

func TestScopedFieldsMergeWithoutOverwriting(t *testing.T) {
	s := fixture(t)
	w := str(objectValue(call(t, s, "workstream.create", "", Object{"title": "work"})["item"]), "id")
	ids := []string{}
	for n := 0; n < 8; n++ {
		ids = append(ids, str(objectValue(call(t, s, "task.add", "", Object{"title": "start", "workstream_id": w})["item"]), "id"))
	}
	before := readEditState(t, s)
	for _, same := range []bool{false, true} {
		failures := make(chan *protocol.Error, len(ids))
		for n, id := range ids {
			if same {
				id = ids[0]
			}
			go func() {
				_, e := scoped(s, before, "task.update", id, Object{"title": fmt.Sprint("new", same, n)})
				failures <- e
			}()
		}
		wins := 0
		for range ids {
			if e := <-failures; e == nil {
				wins++
			} else if e.Code != "revision_conflict" {
				t.Fatal(e)
			}
		}
		if same && wins != 1 || !same && wins != len(ids) {
			t.Fatal("wins", wins)
		}
		if !same {
			if _, e := scoped(s, before, "task.update", ids[0], Object{"description": "independent"}); e != nil {
				t.Fatal(e)
			}
			if _, e := scoped(s, before, "workstream.edited", w, editBody(Object{"op": "task.update", "id": ids[1], "value": Object{"description": "batch"}})); e != nil {
				t.Fatal(e)
			}
			next := readEditState(t, s)
			for n, id := range ids {
				if next.Items[id].Title != fmt.Sprint("new", same, n) {
					t.Fatal("lost field", n)
				}
			}
			if next.Items[ids[0]].Description != "independent" || next.Items[ids[1]].Description != "batch" {
				t.Fatal("lost description")
			}
			before = next
		}
	}
}

func TestScopedRevertedFieldAndDocumentReplacement(t *testing.T) {
	s := fixture(t)
	w := str(objectValue(call(t, s, "workstream.create", "", Object{"title": "first"})["item"]), "id")
	before := readEditState(t, s)
	for _, title := range []string{"second", "first"} {
		call(t, s, "workstream.update", w, Object{"title": title})
	}
	if _, e := scoped(s, before, "workstream.update", w, Object{"title": "third"}); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	if _, e := scoped(s, before, "workstream.update", w, Object{"description": "fine"}); e != nil {
		t.Fatal(e)
	}
	before = readEditState(t, s)
	call(t, s, "task.add", "", Object{"title": "new", "workstream_id": w})
	if _, e := scoped(s, before, "plan.set", w, Object{"body": "lost", "task_ids": []string{}, "validation_ids": []string{}}); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	if _, e := scoped(s, before, "workstream.edited", w, editBody(Object{"op": "plan.update", "value": Object{"body": "safe"}})); e != nil {
		t.Fatal(e)
	}
	if _, e := scoped(s, before, "workstream.edited", w, editBody(Object{"op": "plan.update", "value": Object{"body": "conflict"}})); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
}
