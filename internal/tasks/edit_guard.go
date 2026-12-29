package tasks

import (
	"strings"

	"github.com/jinyongp/devtools/internal/protocol"
)

func editConflict() *protocol.Error {
	return failure("revision_conflict", "The observed fields or their dependencies changed. Read the target again and review the edit.")
}

func (s *State) checkEdit(r Request) *protocol.Error {
	c, e := protocol.ParseEditCondition(r.Options["if-revision"], r.Options["if-match"])
	if e != nil {
		return e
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
	case "workstream.update", "task.update", "validation.update":
		if s.editedFields(owner, id, r.Body) {
			return editConflict()
		}
	case "spec.set":
		if s.edits.changed(id, "spec", "spec.keys") {
			return editConflict()
		}
	case "plan.set":
		if s.edits.changed(id, "plan", "members") {
			return editConflict()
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
	return s.edits.changed(id, "created", "workstream_id", "included")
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
		return s.edits.changed(owner, kind+":"+key)
	}
	return true
}
