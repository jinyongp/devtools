package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

func TestCompletionLossFollowsValidationOwnerAndTransitiveDependents(t *testing.T) {
	s, w, first, second := assessmentFixture(t)
	finishTestTask(s, first)
	finishTestTask(s, second)
	applyTestEvent(s, "workstream.close", w, Object{})
	closeStream := func(depends ...string) string {
		id := ID()
		applyTestEvent(s, "workstream.create", id, Object{"title": "Other"})
		applyTestEvent(s, "workstream.depends", id, Object{"depends_on": depends})
		applyTestEvent(s, "workstream.close", id, Object{})
		return id
	}
	next := closeStream(w)
	last := closeStream(next)
	unrelated := closeStream()
	validation := s.List("validation")[0]
	basis := str(validation.Props, "current_basis")
	record := Event{ID: ID(), Action: "validation.record", Target: validation.ID, Sequence: s.Revision + 1,
		Data: Object{"basis_id": basis, "record_id": ID(), "result": "fail"}}
	want := []string{w, next, last}
	if got := s.affectedCompletions(record); !reflect.DeepEqual(unique(got), unique(want)) {
		t.Fatalf("completion scope %v, want %v", got, want)
	}
	s.Apply(record)
	applyTestEvent(s, "validation.record", validation.ID, Object{"basis_id": basis, "record_id": ID(), "result": "pass"})
	if s.Assessment(first).CompletionStatus != "current" {
		t.Fatal("restored evidence did not apply to the task")
	}
	for _, id := range want {
		if s.definition(id).CloseEpoch != record.Sequence || s.Assessment(id).CompletionStatus != "stale" {
			t.Fatalf("lost the explicit reclose requirement for %s", id)
		}
	}
	if s.definition(unrelated).CloseEpoch != 0 || s.Assessment(unrelated).CompletionStatus != "current" {
		t.Fatal("unrelated completion changed")
	}
}

func TestCompletionScopeIncludesBothSidesOfMembershipChanges(t *testing.T) {
	s, w, task, _ := assessmentFixture(t)
	other := ID()
	applyTestEvent(s, "workstream.create", other, Object{"title": "Other"})
	applyTestEvent(s, "workstream.close", other, Object{})
	applyTestEvent(s, "workstream.close", w, Object{})
	for _, tc := range []struct {
		event Event
		want  []string
	}{
		{Event{Action: "task.attach", Target: task, Data: Object{"workstream_id": other}}, []string{w, other}},
		{Event{Action: "task.detach", Target: task}, []string{w}},
		{Event{Action: "task.add", Target: ID(), Data: Object{"workstream_id": other}}, []string{other}},
		{Event{Action: "validation.add", Target: ID(), Data: Object{"task_id": task}}, []string{w}},
		{Event{Action: "validation.add", Target: ID(), Data: Object{"workstream_id": other}}, []string{other}},
		{Event{Action: "task.add", Target: ID()}, nil},
	} {
		if got := s.affectedCompletions(tc.event); !reflect.DeepEqual(unique(got), unique(tc.want)) {
			t.Errorf("%s: completion scope %v, want %v", tc.event.Action, got, tc.want)
		}
	}
}

func TestEditPreviewFromCurrentSnapshotMatchesFullHistory(t *testing.T) {
	store, workstream, _, _ := currentFixture(t)
	history, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.ReadCurrent(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current.Events) >= len(history.Events) {
		t.Fatal("fixture does not distinguish current state from full history")
	}
	body := editBody(Object{"op": "workstream.update", "value": Object{"title": "Preview updated title"}})
	full, evaluationErr := EvaluateEdit(history, workstream, body, nil)
	if evaluationErr != nil {
		t.Fatal(evaluationErr)
	}
	preview, previewErr := store.Execute(context.Background(), Request{Action: "workstream.edited", Target: workstream, Body: body,
		Options: map[string]string{"if-revision": fmt.Sprint(current.Revision), "dry-run": "true"}})
	if previewErr != nil {
		t.Fatal(previewErr)
	}
	for _, key := range []string{"would_change", "changes", "effects", "impact", "issues", "next_actions", "created_refs", "created_items"} {
		want, _ := json.Marshal(full.Result[key])
		got, _ := json.Marshal(preview[key])
		if string(want) != string(got) {
			t.Fatalf("preview changed %s", key)
		}
	}
}

func TestScopedWorkstreamQueriesMatchFullAssessmentAcrossCompletionAndEdit(t *testing.T) {
	store, workstream, task, validation := currentFixture(t)
	call(t, store, "workstream.create", "", Object{"title": "Unrelated workstream"})
	check := func() {
		t.Helper()
		state, err := store.ReadCurrent(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		currentView := func(i *Item) Object {
			v := state.View(i)
			v["edit_token"] = state.editTokenAt(i.ID, state.Revision)
			return v
		}
		expected, _ := json.Marshal(currentView(state.Items[workstream]))
		rows, err := store.Query(context.Background(), Query{Command: "workstream list", Options: map[string]string{"state": "active"}})
		if err != nil || len(rows["items"].([]any)) != 1 {
			t.Fatal("filtered list changed scope", rows, err)
		}
		row, _ := json.Marshal(rows["items"].([]any)[0])
		if string(row) != string(expected) {
			t.Fatal("filtered list changed assessment")
		}
		w := state.Items[workstream]
		check, err := store.Query(context.Background(), Query{Command: "workstream check", Target: workstream})
		if err != nil || check["closable"] != (state.CanClose(w) == nil) || check["execution_ready"] != state.CanClaim(task) ||
			!reflect.DeepEqual(check["issues"], state.Check(w)) || !reflect.DeepEqual(check["blockers"], state.Assessment(workstream).Blockers) {
			t.Fatal("workstream check changed assessment", check, err)
		}
		for _, command := range []string{"workstream show", "workstream context"} {
			result, err := store.Query(context.Background(), Query{Command: command, Target: workstream})
			if err != nil {
				t.Fatal(err)
			}
			actual, _ := json.Marshal(result["item"])
			if string(actual) != string(expected) {
				t.Fatalf("%s changed assessment", command)
			}
			if command == "workstream context" {
				for _, view := range result["tasks"].([]any) {
					item := state.Items[str(objectValue(view), "id")]
					want, _ := json.Marshal(currentView(item))
					got, _ := json.Marshal(view)
					if string(want) != string(got) {
						t.Fatal("context changed task assessment")
					}
				}
			}
		}
	}
	check()
	claim := call(t, store, "run.claimed", task, Object{})
	token := str(claim, "context")
	recordPass(t, store, validation, token)
	call(t, store, "task.completed", task, Object{"summary": "complete"}, "context", token)
	check()
	call(t, store, "workstream.edited", workstream, editBody(Object{"op": "task.update", "id": task, "value": Object{"description": "changed"}}))
	check()
}

func TestScopedAssessmentsPreservePrerequisitesMembersAndEvidence(t *testing.T) {
	state, _ := benchmarkActiveWorkstreamState(4 << 10)
	workstreams := state.List("workstream")
	target, prerequisite, unrelated := workstreams[0], workstreams[1], workstreams[2]
	target.Depends = []string{prerequisite.ID}
	prerequisite.State = "done"
	state.definition(prerequisite.ID).Completions = []CompletionBasis{{Revision: 1, Signature: "stale"}}
	tasks := state.List("task")
	for _, item := range tasks {
		if item.Workstream == target.ID {
			id := ID()
			state.Items[id] = &Item{ID: id, Kind: "validation", State: "open", Depends: []string{}, Props: Object{"task_id": item.ID, "method": "test", "required": true}}
			state.Tracking[id] = newDefinitionBasis(1)
			break
		}
	}
	full := state.Assessments()
	state.assessments = nil
	scoped := state.assessTargets([]string{target.ID})
	for id, assessment := range scoped {
		if !reflect.DeepEqual(assessment, full[id]) {
			t.Fatalf("assessment changed for %s", id)
		}
	}
	if _, ok := scoped[target.ID]; !ok {
		t.Fatal("missing selected workstream")
	}
	if _, ok := scoped[prerequisite.ID]; !ok {
		t.Fatal("missing prerequisite workstream")
	}
	if _, ok := scoped[unrelated.ID]; ok {
		t.Fatal("assessed unrelated workstream")
	}
	for _, item := range tasks {
		if item.Workstream == target.ID || item.Workstream == prerequisite.ID {
			if _, ok := scoped[item.ID]; !ok {
				t.Fatal("missing task in selected closure")
			}
		}
	}
	if state.assessments != nil {
		t.Fatal("scoped assessment replaced mutation-wide cache")
	}
}
