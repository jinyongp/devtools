package tasks

import "github.com/jinyongp/devtools/internal/protocol"

// Follow prerequisites as well as membership. A changed edge or membership
// itself invalidates the observation even when the old endpoint disappeared.
func (s *State) definitionChanged(id string, evidence bool) bool {
	pending := []string{id}
	seen := map[string]bool{}
	for len(pending) > 0 {
		x := pending[0]
		pending = pending[1:]
		if seen[x] {
			continue
		}
		seen[x] = true
		i := s.Items[x]
		if i == nil || s.unstableItem(x) || s.edits.changed(x, "definition", "state", "completion", "depends_on", "spec", "plan", "spec.keys", "members", "validations") {
			return true
		}
		if i.Kind == "workstream" {
			for _, t := range s.workstreamTasks(x) {
				// Excluded tasks may retain their execution until release.
				if s.edits.changed(t.ID, "run") {
					return true
				}
				if s.Included(t) {
					pending = append(pending, t.ID)
				}
			}
		}
		pending = append(pending, i.Depends...)
	}
	for _, v := range s.List("validation") {
		o := s.owner(v)
		if o == nil || !seen[o.ID] {
			continue
		}
		if s.edits.changed(v.ID, "included", "definition", "required") || evidence && v.Props["required"] != false && s.Included(v) && s.edits.changed(v.ID, "evidence") {
			return true
		}
	}
	return false
}

func (s *State) transitionChanged(id, action string) bool {
	if action == "workstream.close" || action == "workstream.activate" {
		return s.definitionChanged(id, true)
	}
	if s.edits.changed(s.Items[id].Workstream, "state") {
		return true
	}
	for _, affected := range arr(s.Impact(id), "affected_ids") {
		if s.edits.changed(affected, "state", "hold", "run", "incoming", "members", "workstream_id", "included", "completion") {
			return true
		}
	}
	return false
}

func (s *State) requireFree(item *Item) *protocol.Error {
	impact := s.Impact(item.ID)
	if len(arr(impact, "running_ids")) > 0 || len(arr(impact, "completed_ids")) > 0 {
		return conflict("transition_conflict", append(arr(impact, "running_ids"), arr(impact, "completed_ids")...))
	}
	return nil
}

func (s *State) requireOpen(item *Item, action string) *protocol.Error {
	if s.Version == JournalVersion && action == "workstream.close" && item.State == "done" && s.definition(item.ID).Activated {
		return nil
	}
	if item.Kind == "task" && item.State != "open" || item.Kind == "workstream" && item.State != "draft" && item.State != "active" {
		return conflict("transition_conflict", []string{item.ID})
	}
	return nil
}
