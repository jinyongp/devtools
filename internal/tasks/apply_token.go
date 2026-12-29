package tasks

import "github.com/jinyongp/devtools/internal/protocol"

// Calculate this with request-local IDs on both paths. Allocated UUIDs,
// timestamps, unrelated issues and revision numbers are deliberately absent.
func (s *State) previewToken(r Request, position int, result Object) string {
	base := s.editTokenAt(r.Target, position)
	if base == "" {
		return ""
	}
	impact := objectValue(result["impact"])
	if _, ok := result["impact"]; !ok {
		impact = result
	}
	ids := append([]string{}, arr(impact, "affected_ids")...)
	ids = append(ids, r.Target)
	for _, c := range objects(result, "changes") {
		ids = append(ids, str(c, "target_id"))
	}
	observed := Object{}
	for _, id := range unique(ids) {
		if i := s.Items[id]; i != nil {
			if s.edits.changed(id, "run", "state", "completion", "included", "evidence") {
				return ""
			}
			run := ""
			if active := s.Current(id); active != nil {
				run = active.ID
			}
			a := s.Assessment(id)
			observed[id] = []any{i.State, s.Included(i), run, a.ExecutionStatus, a.CompletionStatus}
		}
	}
	review := Object{"body": r.Body, "changes": result["changes"], "effects": result["effects"], "impact": impact, "observed": observed}
	return protocol.EditToken(true, position, "task-apply", base, r.Action, hash(review))
}

func impactAction(kind string, body Object) string {
	if len(body) == 0 {
		return ""
	}
	if _, ok := body["depends_on"]; ok {
		if len(body) == 1 {
			return kind + ".depends"
		}
		return ""
	}
	if _, ok := body["workstream_id"]; ok {
		return ""
	}
	return kind + ".update"
}

func (s *State) verifyPreview(r Request, c protocol.EditCondition) bool {
	if c.Position <= 0 || c.Position > s.Revision || r.Options["dry-run"] == "true" {
		return false
	}
	if r.Action == "workstream.edited" {
		x, e := EvaluateEdit(s, r.Target, r.Body, nil)
		return e == nil && s.previewToken(r, c.Position, x.Result) == c.Match
	}
	i := s.Items[r.Target]
	if i == nil || r.Action != impactAction(i.Kind, r.Body) {
		return false
	}
	impact, handled, e := proposedEditImpact(s, i, i.Kind, r.Body)
	if e != nil {
		return false
	}
	if !handled {
		impact = s.Impact(i.ID)
	}
	return s.previewToken(r, c.Position, impact) == c.Match
}
