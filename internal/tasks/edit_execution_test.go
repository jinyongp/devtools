package tasks

import (
	"context"
	"testing"
)

func TestScopedSyncAndUnclaimDistinguishOwnerFromUnrelatedActivity(t *testing.T) {
	s, w, task, _ := currentFixture(t)
	claim := call(t, s, "run.claimed", task, Object{})
	other := itemID(call(t, s, "task.add", "", Object{"title": "unrelated"}))
	second := call(t, s, "run.claimed", other, Object{})
	snapshot := readEditState(t, s)
	req := func(action string) Request {
		return Request{Action: action, Target: task, Body: Object{"reason": "reviewed"}, Options: map[string]string{"request-id": ID(), "if-match": snapshot.editTokenAt(task, snapshot.Revision)}}
	}
	sync := func() *Request { r := req("run.synced"); r.Options["context"] = str(claim, "context"); return &r }
	progress := func() {
		call(t, s, "run.checkpointed", runID(second), Object{"summary": "other"}, "context", str(second, "context"))
	}
	call(t, s, "workstream.edited", w, editBody(Object{"op": "plan.update", "value": Object{"body": "new"}}))
	if _, e := s.Execute(context.Background(), *sync()); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	snapshot = readEditState(t, s)
	progress()
	if _, e := s.Execute(context.Background(), *sync()); e != nil {
		t.Fatal(e)
	}
	snapshot = readEditState(t, s)
	revoke := req("run.revoked")
	revoke.Options["expected-run"] = runID(claim)
	newer := call(t, s, "run.taken_over", task, Object{}, "expected-run", runID(claim))
	if _, e := s.Execute(context.Background(), revoke); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	snapshot = readEditState(t, s)
	if _, e := s.Execute(context.Background(), *sync()); e == nil {
		t.Fatal("stale context accepted")
	}
	progress()
	revoke = req("run.revoked")
	revoke.Options["expected-run"] = runID(newer)
	if _, e := s.Execute(context.Background(), revoke); e != nil {
		t.Fatal(e)
	}
}

func TestScopedValidationBasisAndWaiver(t *testing.T) {
	s, w, task, _ := currentFixture(t)
	v := itemID(call(t, s, "validation.add", "", Object{"title": "integration", "method": "test", "workstream_id": w}))
	snapshot := readEditState(t, s)
	call(t, s, "task.update", task, Object{"description": "new"})
	if _, e := scoped(s, snapshot, "validation.basis", v, Object{"code": []any{}}); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	snapshot = readEditState(t, s)
	call(t, s, "task.add", "", Object{"title": "unrelated"})
	if _, e := scoped(s, snapshot, "validation.basis", v, Object{"code": []any{}}); e != nil {
		t.Fatal(e)
	}
	snapshot = readEditState(t, s)
	call(t, s, "task.update", task, Object{"title": "display name"})
	if _, e := scoped(s, snapshot, "validation.waive", v, Object{"reason": "waive"}); e != nil {
		t.Fatal(e)
	}
	if _, e := scoped(s, snapshot, "validation.unwaive", v, Object{"reason": "stale"}); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
}
