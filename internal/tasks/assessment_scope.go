package tasks

// A task's dependencies stay within its workstream. Only its owner and the
// workstreams downstream of that owner can lose a current completion. Check
// both owners on moves, and follow dependencies through non-closed streams.
func (s *State) affectedCompletions(e Event) []string {
	if s.Version != JournalVersion {
		return nil
	}
	var pending []string
	add := func(id string) {
		if id != "" {
			pending = append(pending, id)
		}
	}
	if item := s.Items[e.Target]; item != nil {
		switch item.Kind {
		case "workstream":
			add(item.ID)
		case "task":
			add(item.Workstream)
		case "validation":
			add(s.validationWorkstream(item))
		}
	}
	// An edit targets its workstream. Older individual adds and moves
	// carry the new membership in the event, outside the current projection.
	switch e.Action {
	case "task.add", "task.attach":
		add(str(e.Data, "workstream_id"))
	case "validation.add":
		add(s.validationWorkstream(&Item{Props: e.Data}))
	}
	if len(pending) == 0 {
		return nil
	}
	dependents := map[string][]string{}
	for _, w := range s.Items {
		if w.Kind == "workstream" {
			for _, id := range w.Depends {
				dependents[id] = append(dependents[id], w.ID)
			}
		}
	}
	var candidates []string
	seen := map[string]bool{}
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[id] {
			continue
		}
		seen[id] = true
		pending = append(pending, dependents[id]...)
		if s.mayHaveCurrentWorkstreamCompletion(s.Items[id]) {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	before := s.assessTargets(candidates)
	current := candidates[:0]
	for _, id := range candidates {
		if before[id].CompletionStatus == "current" {
			current = append(current, id)
		}
	}
	return current
}

// assessTargets includes the selected workstreams and their prerequisites.
// Never install a partial result on a mutable state.
func (s *State) assessTargets(targets []string) map[string]Assessment {
	if s.assessments != nil || s.Version != JournalVersion {
		return s.Assessments()
	}
	members := map[string][]string{}
	validations := map[string][]string{}
	for id, item := range s.Items {
		if item.Kind == "task" && item.Workstream != "" {
			members[item.Workstream] = append(members[item.Workstream], id)
		}
		if item.Kind == "validation" {
			if owner := s.owner(item); owner != nil {
				validations[owner.ID] = append(validations[owner.ID], id)
			}
		}
	}
	items := map[string]*Item{}
	pending := append([]string{}, targets...)
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if items[id] != nil {
			continue
		}
		item := s.Items[id]
		if item == nil {
			continue
		}
		items[id] = item
		pending = append(pending, item.Depends...)
		pending = append(pending, validations[id]...)
		if item.Kind == "workstream" {
			pending = append(pending, members[id]...)
		}
		if item.Kind == "task" && item.Workstream != "" {
			pending = append(pending, item.Workstream)
		}
		if item.Kind == "validation" {
			if owner := s.owner(item); owner != nil {
				pending = append(pending, owner.ID)
			}
		}
	}
	scope := &State{Items: items, Runs: s.Runs, Tracking: s.Tracking, Version: s.Version, Revision: s.Revision}
	return scope.Assessments()
}

func editScopes(before, after *State, owners []string) (*State, *State) {
	edges := map[string][]string{}
	for _, state := range []*State{before, after} {
		for _, w := range state.Items {
			if w.Kind == "workstream" {
				for _, dep := range w.Depends {
					edges[w.ID] = append(edges[w.ID], dep)
					edges[dep] = append(edges[dep], w.ID)
				}
			}
		}
	}
	pending := append([]string{}, owners...)
	seen := map[string]bool{}
	for len(pending) != 0 {
		id := pending[0]
		pending = pending[1:]
		if !seen[id] {
			seen[id] = true
			pending = append(pending, edges[id]...)
		}
	}
	scope := func(s *State) *State {
		items := map[string]*Item{}
		for id, i := range s.Items {
			if seen[id] || seen[i.Workstream] || i.Kind == "validation" && seen[s.validationWorkstream(i)] {
				items[id] = i
			}
		}
		return &State{Items: items, Runs: s.Runs, Tracking: s.Tracking, Version: s.Version, Revision: s.Revision}
	}
	return scope(before), scope(after)
}
