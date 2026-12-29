package tasks

import (
	"strings"

	"github.com/jinyongp/devtools/internal/protocol"
)

// The log is derived for one observed request boundary. It contains no
// values, and need not be persisted or trusted across generations.
type editWindow struct {
	conflictField string
	compareBasis  bool
	baseline      map[string]Assessment
	from          int
	split         bool
	last          map[string]map[string]int
}

func compareBasis(action string) bool {
	switch action {
	case "run.synced", "validation.basis", "validation.waive", "validation.unwaive":
		return true
	}
	return false
}

func (w *editWindow) mark(id string, seq int, fields ...string) {
	if id == "" {
		return
	}
	if w.last == nil {
		w.last = map[string]map[string]int{}
	}
	if w.last[id] == nil {
		w.last[id] = map[string]int{}
	}
	for _, field := range fields {
		w.last[id][field] = seq
	}
}

func (w *editWindow) changed(id string, fields ...string) bool {
	if w == nil {
		return false
	}
	for _, field := range fields {
		if w.last[id][field] > w.from {
			w.conflictField, _, _ = strings.Cut(field, ":")
			return true
		}
	}
	return false
}

func (s *State) editTokenAt(id string, position int) string {
	p := s.observation
	i := s.Items[id]
	if p == nil || p.info.V3 == nil || i == nil || position <= 0 {
		return ""
	}
	return protocol.EditToken(false, position, "tasks", p.info.V3.Root, p.info.V3.Generation, p.store.Profile, i.Kind, id)
}

func (s *State) observed(id string, c protocol.EditCondition) bool {
	if c.Position <= 0 || c.Position > s.Revision || s.Items[id] == nil || c.Match != s.editTokenAt(id, c.Position) {
		return false
	}
	if c.Position == s.Revision {
		return true
	}
	return s.edits != nil && s.edits.from == c.Position && !s.edits.split && !s.edits.changed(id, "created")
}

// Capture only actual writes, including implicit cleanup and old/new
// memberships. Replaying every transition preserves change-then-revert.
func (s *State) watchEvent(e Event, completions []string) func() {
	w := s.edits
	if w.compareBasis && e.Sequence == w.from+1 {
		// The reducer discards the cached map on Apply. Retain its exact
		// semantic signatures, including prerequisite results and key epochs.
		w.baseline = s.Assessments()
	}
	if e.Sequence == w.from+1 && len(s.Events) > 0 && s.Events[len(s.Events)-1].RequestID == e.RequestID {
		w.split = true
	}
	switch e.Action {
	case "run.checkpointed", "run.resumed":
		w.mark(e.Target, e.Sequence, "activity")
		return func() {}
	case "run.synced", "run.claimed", "run.released", "run.taken_over", "run.revoked", "task.completed":
		w.mark(e.Target, e.Sequence, "run")
	case "validation.basis", "validation.record", "validation.accept", "validation.waive", "validation.unwaive":
		w.mark(e.Target, e.Sequence, "evidence", strings.TrimPrefix(e.Action, "validation."))
	}
	ids := []string{e.Target}
	ids = append(ids, completions...)
	for _, p := range objects(e.Data, "patches") {
		ids = append(ids, str(p, "id"))
	}
	if e.Action == "workstream.cancel" {
		for id, i := range s.Items {
			if i.Workstream == e.Target {
				ids = append(ids, id)
			}
		}
	}
	if e.Action == "task.attach" || e.Action == "task.detach" || e.Action == "task.add" {
		ids = append(ids, str(e.Data, "workstream_id"))
		if i := s.Items[e.Target]; i != nil {
			ids = append(ids, i.Workstream)
		}
	}
	type image struct {
		fields      Object
		owner       string
		deps, order []string
	}
	capture := func(id string) image {
		i := s.Items[id]
		if i == nil {
			return image{}
		}
		b := s.definition(id)
		owner := i.Workstream
		if i.Kind == "validation" {
			owner = s.validationWorkstream(i)
		}
		fields := Object{"title": i.Title, "description": i.Description, "state": i.State, "workstream_id": owner, "depends_on": i.Depends, "included": !b.Removed, "definition": b.Epoch, "completion": b.CloseEpoch}
		for _, key := range []string{"hold", "method", "required", "acceptance", "acceptance_keys", "task_id", "current_basis"} {
			fields[key] = i.Props[key]
		}
		if i.Kind == "workstream" {
			delete(fields, "acceptance")
			for _, k := range []string{"spec", "plan"} {
				fields[k] = b.BodyEpochs[k]
			}
			for k, v := range b.KeyEpochs {
				fields[k] = v
			}
			plan := objectValue(i.Props["plan"])
			fields["members"] = []any{plan["task_ids"], plan["validation_ids"]}
			for _, ac := range objects(objectValue(i.Props["spec"]), "acceptance") {
				for _, key := range arr(ac, "requirement_keys") {
					k := "use:requirement:" + key
					fields[k] = append(arr(fields, k), str(ac, "key"))
				}
			}
		}
		return image{fields, owner, i.Depends, append([]string{}, b.Order...)}
	}
	before := map[string]image{}
	for _, id := range ids {
		before[id] = capture(id)
	}
	return func() {
		for id, old := range before {
			next := capture(id)
			if old.fields == nil && next.fields != nil {
				w.mark(id, e.Sequence, "created")
			}
			for k, v := range next.fields {
				if !sameJSON(old.fields[k], v) {
					w.mark(id, e.Sequence, k)
					if strings.HasPrefix(k, "acceptance:") || strings.HasPrefix(k, "requirement:") {
						w.mark(id, e.Sequence, "spec.keys")
					}
				}
			}
			if old.owner != next.owner || w.last[id]["included"] == e.Sequence {
				w.mark(old.owner, e.Sequence, "members")
				w.mark(next.owner, e.Sequence, "members")
				w.mark(str(next.fields, "task_id"), e.Sequence, "validations")
			}
			if old.owner != next.owner || w.last[id]["acceptance_keys"] == e.Sequence || w.last[id]["included"] == e.Sequence {
				for _, img := range []image{old, next} {
					for _, key := range arr(img.fields, "acceptance_keys") {
						w.mark(img.owner, e.Sequence, "use:acceptance:"+key)
					}
				}
			}
			for k := range old.fields {
				if strings.HasPrefix(k, "use:requirement:") && next.fields[k] == nil {
					w.mark(id, e.Sequence, k)
				}
			}
			if !sameJSON(old.deps, next.deps) {
				for _, dep := range append(append([]string{}, old.deps...), next.deps...) {
					if contains(old.deps, dep) != contains(next.deps, dep) {
						w.mark(dep, e.Sequence, "incoming")
					}
				}
			}
			if !sameJSON(old.order, next.order) {
				w.mark(id, e.Sequence, "order")
				prev := func(ids []string) map[string]string {
					m := map[string]string{}
					last := ""
					for _, x := range ids {
						m[x] = last
						last = x
					}
					m[""] = last
					return m
				}
				a, b := prev(old.order), prev(next.order)
				for _, x := range append(append([]string{""}, old.order...), next.order...) {
					if a[x] != b[x] {
						w.mark(x, e.Sequence, "prev")
						w.mark(a[x], e.Sequence, "next")
						w.mark(b[x], e.Sequence, "next")
					}
				}
			}
		}
	}
}
