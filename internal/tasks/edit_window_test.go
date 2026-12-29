package tasks

import (
	"context"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/protocol"
	"testing"
)

func TestEditWindowSurvivesCheckpointAndDetectsABA(t *testing.T) {
	s := fixture(t)
	ctx := context.Background()
	first := call(t, s, "task.add", "", Object{"title": "first"})
	id := str(objectValue(first["item"]), "id")
	state, e := s.ReadCurrent(ctx)
	if e != nil {
		t.Fatal(e)
	}
	token, err := protocol.ParseEditCondition("", state.editTokenAt(id, state.Revision))
	if err != nil || !state.observed(id, token) {
		t.Fatal(err)
	}
	other := call(t, s, "task.add", "", Object{"title": "other"})
	otherID := str(objectValue(other["item"]), "id")
	for _, title := range []string{"changed", "first"} {
		call(t, s, "task.update", id, Object{"title": title})
	}
	for n := 0; n < 2; n++ {
		current, e := s.readSince(ctx, false, maintenance.ProfileQuery, token.Position)
		if e != nil {
			t.Fatal(e)
		}
		if !current.observed(id, token) || current.observed(otherID, token) || !current.edits.changed(id, "title") || current.edits.changed(id, "description") {
			t.Fatal("field history", current.edits)
		}
		forged, _ := protocol.ParseEditCondition("", current.editTokenAt(otherID, token.Position))
		if current.observed(otherID, forged) {
			t.Fatal("token predates object")
		}
		if n == 0 {
			s.checkpointAfterAppend(ctx, current, current.observation)
		}
		current.observation.info.V3.Generation = ID()
		if current.observed(id, token) {
			t.Fatal("generation rebound")
		}
	}
}

func TestEditWindowAtomicBoundaryAndRelations(t *testing.T) {
	s, w, a, b := assessmentFixture(t)
	s.edits = &editWindow{from: s.Revision}
	s.Apply(Event{Action: "task.depends", Target: b, Data: Object{"depends_on": []string{a}}, ID: ID(), Sequence: s.Revision + 1, RequestID: s.Events[len(s.Events)-1].RequestID, At: stamp()})
	if !s.edits.split || !s.edits.changed(a, "incoming") || !s.edits.changed(b, "depends_on") {
		t.Fatal(s.edits)
	}
	for _, op := range []Object{{"op": "task.remove", "id": a}, {"op": "task.restore", "id": a}, {"op": "requirement.remove", "key": "R1"}, {"op": "requirement.restore", "key": "R1"}} {
		x, e := EvaluateEdit(s, w, editBody(op), nil)
		if e != nil {
			t.Fatal(e)
		}
		applyTestEvent(s, x.Event.Action, w, x.Event.Data)
	}
	if !s.edits.changed(a, "included") || !s.edits.changed(w, "requirement:R1") || s.edits.changed(w, "plan") {
		t.Fatal(s.edits)
	}
}
