package tasks

import (
	"strings"

	"github.com/jinyongp/devtools/internal/protocol"
)

func editConflict() *protocol.Error {
	return failure("revision_conflict", "The observed fields or their dependencies changed. Read the target again and review the edit.")
}

func (s *State) checkEdit(r Request) *protocol.Error {
	if s.edits != nil {
		s.edits.conflictField = ""
	}
	c, e := protocol.ParseEditCondition(r.Options["if-revision"], r.Options["if-match"])
	if e != nil {
		return e
	}
	if c.Preview {
		if !s.verifyPreview(r, c) {
			return editConflict()
		}
		c.Match = s.editTokenAt(r.Target, c.Position)
	}
	if !s.observed(r.Target, c) {
		return editConflict()
	}
	if c.Position == s.Revision {
		return nil
	}
	id := r.Target
	if s.unstableItem(id) {
		return editConflict()
	}
	owner := s.Items[id].Workstream
	if s.Items[id].Kind == "validation" {
		owner = s.validationWorkstream(s.Items[id])
	}
	switch r.Action {
	case "run.revoked":
		if s.edits.changed(id, "run", "activity", "state") {
			return editConflict()
		}
	case "run.synced":
		if s.edits.changed(id, "run", "state", "hold") || s.edits.baseline[id].Signature != s.Assessment(id).Signature {
			return editConflict()
		}
	case "validation.basis", "validation.waive", "validation.unwaive":
		o := s.owner(s.Items[id])
		if o == nil || s.edits.changed(id, "definition", "evidence") || s.edits.changed(o.ID, "run", "state") || s.edits.baseline[o.ID].Signature != s.Assessment(o.ID).Signature {
			return editConflict()
		}
	case "task.hold", "task.unhold", "task.cancel", "task.reopen", "workstream.cancel", "workstream.reopen", "workstream.activate", "workstream.close":
		if s.transitionChanged(id, r.Action) {
			return editConflict()
		}
	case "workstream.update", "task.update", "validation.update":
		if s.editedFields(owner, id, r.Body) {
			return editConflict()
		}
	case "spec.set":
		if s.edits.changed(id, "spec", "spec.keys") {
			return editConflict()
		}
		for _, a := range objects(objectValue(s.Items[id].Props["spec"]), "acceptance") {
			key := str(a, "key")
			if keyed(objects(r.Body, "acceptance"), key) == nil && s.edits.changed(id, "use:acceptance:"+key) {
				return editConflict()
			}
		}
	case "plan.set":
		if s.edits.changed(id, "plan", "members") {
			return editConflict()
		}
	case "task.depends", "workstream.depends":
		if s.edgesChanged(id, r.Body) {
			return editConflict()
		}
	case "task.attach", "task.detach":
		destination := str(r.Body, "workstream_id")
		if s.edits.changed(id, "depends_on", "incoming", "run", "state", "validations", "acceptance_keys") ||
			s.edits.changed(owner, "state") || s.unstableItem(destination) || s.edits.changed(destination, "state") {
			return editConflict()
		}
		for _, v := range s.List("validation") {
			if str(v.Props, "task_id") == id && s.edits.changed(v.ID, "acceptance_keys", "included") {
				return editConflict()
			}
		}
	case "workstream.edited":
		ops, e := editOperations(r.Body)
		if e != nil {
			return e
		}
		for _, op := range ops {
			if s.operationChanged(id, op) {
				return editConflict()
			}
		}
	default:
		return editConflict()
	}
	return nil
}

func (s *State) unstableItem(id string) bool {
	if i := s.Items[id]; i != nil && i.Kind == "validation" && s.edits.changed(str(i.Props, "task_id"), "workstream_id", "included") {
		return true
	}
	return s.edits.changed(id, "created", "workstream_id", "included")
}

func (s *State) edgesChanged(id string, body Object) bool {
	if s.edits.changed(id, "depends_on") {
		return true
	}
	for _, dep := range arr(body, "depends_on") {
		if s.unstableItem(dep) {
			return true
		}
	}
	// The evaluator checks the resulting graph for cycles, including paths
	// formed by a concurrent change to an otherwise independent edge.
	return false
}

func (s *State) editedFields(owner, id string, value Object) bool {
	for k := range value {
		if s.edits.changed(id, k) {
			return true
		}
	}
	for _, key := range arr(value, "acceptance_keys") {
		if s.edits.changed(owner, "acceptance:"+key) {
			return true
		}
	}
	return false
}

func (s *State) operationChanged(owner string, op editOperation) bool {
	id := str(op.Body, "id")
	value := objectValue(op.Body["value"])
	if s.unstableItem(id) {
		return true
	}
	kind, _, _ := strings.Cut(op.Name, ".")
	switch op.Name {
	case "task.depends.set", "workstream.depends.set":
		if kind == "workstream" {
			id = owner
		}
		return s.edgesChanged(id, op.Body)
	case "task.remove", "task.restore", "validation.remove", "validation.restore":
		return s.edits.changed(id, "incoming", "depends_on", "validations", "acceptance_keys", "state", "run", "evidence", "definition", "title")
	case "task.move":
		anchor, side := str(op.Body, "before_id"), "prev"
		if anchor == "" {
			anchor, side = str(op.Body, "after_id"), "next"
		}
		return s.unstableItem(anchor) || s.edits.changed(id, "prev", "next") || s.edits.changed(anchor, side)
	case "task.update", "validation.update":
		return s.editedFields(owner, id, value)
	case "task.add", "validation.add":
		return s.unstableItem(str(value, "task_id")) || s.editedFields(owner, "", value)
	case "workstream.update":
		return s.editedFields(owner, owner, value)
	case "plan.update", "spec.update":
		return s.edits.changed(owner, kind)
	}
	if kind == "requirement" || kind == "acceptance" {
		key := str(op.Body, "key")
		if key == "" {
			key = str(value, "key")
		}
		for _, ref := range arr(value, "requirement_keys") {
			if s.edits.changed(owner, "requirement:"+ref) {
				return true
			}
		}
		if op.Name == "acceptance.remove" && s.edits.changed(owner, "use:acceptance:"+key) {
			return true
		}
		if op.Name == "requirement.remove" && s.edits.changed(owner, "use:requirement:"+key) {
			return true
		}
		return s.edits.changed(owner, kind+":"+key)
	}
	return true
}
