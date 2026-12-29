package tasks

import (
	"context"
	"fmt"
	"testing"
)

func previewRequest(t *testing.T, s Store, w string, body Object) Request {
	t.Helper()
	state := readEditState(t, s)
	r := Request{Action: "workstream.edited", Target: w, Body: body, Options: map[string]string{"if-match": state.editTokenAt(w, state.Revision), "dry-run": "true"}}
	out, e := s.Execute(context.Background(), r)
	if e != nil || str(out, "apply_token") == "" {
		t.Fatal("preview", e)
	}
	if readEditState(t, s).Revision != state.Revision {
		t.Fatal("preview wrote events")
	}
	r.Options = map[string]string{"request-id": ID(), "if-match": str(out, "apply_token")}
	return r
}

func TestApplyTokenBindsImpactAndAllowsIndependentChanges(t *testing.T) {
	s, w, a, b, _ := relationFixture(t)
	ctx := context.Background()
	body := editBody(Object{"op": "task.update", "id": a, "value": Object{"description": "behavior"}})
	r := previewRequest(t, s, w, body)
	changed := r
	changed.Body = editBody(Object{"op": "task.update", "id": a, "value": Object{"description": "different"}})
	if _, e := s.Execute(ctx, changed); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	call(t, s, "task.depends", b, Object{"depends_on": []string{a}})
	if _, e := s.Execute(ctx, r); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	r = previewRequest(t, s, w, body)
	call(t, s, "task.add", "", Object{"workstream_id": w, "title": "unrelated"})
	call(t, s, "task.update", a, Object{"title": "rename"})
	out, e := s.Execute(ctx, r)
	if e != nil {
		t.Fatal(e)
	}
	replay, e := s.Execute(ctx, r)
	if e != nil || replay["replayed"] != true || num(out, "revision") != num(replay, "revision") {
		t.Fatal("preview replay", e)
	}
	if i := readEditState(t, s).Items[a]; i.Title != "rename" || i.Description != "behavior" {
		t.Fatal("lost edit")
	}
}

func TestApplyTokenProtectsOwnershipAndLocalRefs(t *testing.T) {
	s, w, a, _ := currentFixture(t)
	ctx := context.Background()
	body := editBody(Object{"op": "task.update", "id": a, "value": Object{"description": "behavior"}})
	r := previewRequest(t, s, w, body)
	claim := call(t, s, "run.claimed", a, Object{})
	if _, e := s.Execute(ctx, r); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	r = previewRequest(t, s, w, body)
	call(t, s, "run.checkpointed", runID(claim), Object{"summary": "still working"}, "context", str(claim, "context"))
	if _, e := s.Execute(ctx, r); e != nil {
		t.Fatal(e)
	}
	ops := []Object{}
	for n := 0; n < 100; n++ {
		ref := fmt.Sprint("t", n)
		ops = append(ops, Object{"op": "task.add", "ref": ref, "value": Object{"title": "task"}}, Object{"op": "validation.add", "value": Object{"title": "check", "method": "test", "task_id": "@" + ref}})
	}
	r = previewRequest(t, s, w, editBody(ops...))
	switched := r
	ops[0], ops[2] = ops[2], ops[0]
	switched.Body = editBody(ops...)
	if _, e := s.Execute(ctx, switched); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	if out, e := s.Execute(ctx, r); e != nil || len(objectValue(out["created_refs"])) != 100 {
		t.Fatal("local refs", e)
	}
}
