package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/jinyongp/devtools/internal/collectionquery"
	"maps"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/location"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/retention"
)

type Query struct {
	Command     string
	Target      string
	Options     map[string]string
	ListOptions map[string][]string
	Body        Object
	// CursorProfile binds a cached result to the caller's original name.
	CursorProfile        string
	referenceFingerprint string
}

const contextResponseMax = 2 << 20

func contextResponseSize(data Object) (int, error) {
	var body bytes.Buffer
	if err := protocol.Success(&body, data); err != nil {
		return 0, err
	}
	return body.Len(), nil
}

func compactContextItem(item Object) Object {
	compact := Object{}
	for _, key := range []string{"id", "kind", "title", "description", "state", "running", "ready", "workstream_id", "definition_revision", "created_at", "updated_at", "edit_token"} {
		if value, ok := item[key]; ok {
			compact[key] = value
		}
	}
	return compact
}

func currentRunInDirectory(run *Run, directory string) bool {
	return run.State == "running" && location.Same(run.Directory, directory)
}

type Snapshot struct {
	Projection  int       `json:"projection_version"`
	Fingerprint string    `json:"fingerprint"`
	Expires     time.Time `json:"expires"`
	Revision    int       `json:"revision"`
	Items       []any     `json:"items"`
}

const graphSnapshotVersion = 1

type GraphSnapshot struct {
	Version    int                 `json:"version"`
	Projection int                 `json:"projection_version"`
	Profile    string              `json:"profile"`
	Kind       string              `json:"kind"`
	Expires    time.Time           `json:"expires"`
	Revision   int                 `json:"revision"`
	Nodes      map[string]Object   `json:"nodes"`
	OrderedIDs []string            `json:"ordered_ids"`
	Upstream   map[string][]string `json:"upstream"`
	Downstream map[string][]string `json:"downstream"`
}

func (s Store) cacheDirectory() string {
	if s.Cache != "" {
		return s.Cache
	}
	return filepath.Join(s.Directory, "cache")
}

func positive(o map[string]string, k string, def, max int) (int, *protocol.Error) {
	if o[k] == "" {
		return def, nil
	}
	n, e := strconv.Atoi(o[k])
	if e != nil || n < 1 || n > max {
		return 0, failure("invalid_argument", "Numeric option is outside its allowed range.")
	}
	return n, nil
}

// GraphDepthPattern is shared by the CLI schema and both graph query paths.
const GraphDepthPattern = `^(0|[1-9]|1[0-9]|20)$`

var graphDepthPattern = regexp.MustCompile(GraphDepthPattern)

func graphOptions(options map[string]string) (string, int, *protocol.Error) {
	depth := 3
	if value := options["depth"]; value != "" {
		if !graphDepthPattern.MatchString(value) {
			return "", 0, failure("invalid_argument", "Numeric option is outside its allowed range.")
		}
		depth, _ = strconv.Atoi(value)
	}
	direction := options["direction"]
	if direction == "" {
		direction = "upstream"
	}
	if direction != "upstream" && direction != "downstream" {
		return "", 0, failure("invalid_argument", "Choose upstream or downstream.")
	}
	return direction, depth, nil
}

func proposedEditImpact(s *State, item *Item, kind string, body Object) (Object, bool, *protocol.Error) {
	operations := []any{}
	target := item.ID
	switch kind {
	case "workstream":
		value := Object{}
		for _, field := range []string{"title", "description"} {
			if v, ok := body[field]; ok {
				value[field] = v
			}
		}
		if len(value) > 0 {
			operations = append(operations, Object{"op": "workstream.update", "value": value})
		}
		if v, ok := body["depends_on"]; ok {
			operations = append(operations, Object{"op": "workstream.depends.set", "depends_on": v})
		}
	case "task":
		if item.Workstream == "" {
			return nil, false, nil
		}
		if proposed, ok := body["workstream_id"]; ok && proposed != item.Workstream {
			return nil, false, nil
		}
		target = item.Workstream
		value := Object{}
		for _, field := range []string{"title", "description", "acceptance", "acceptance_keys"} {
			if v, ok := body[field]; ok {
				value[field] = v
			}
		}
		if len(value) > 0 {
			operations = append(operations, Object{"op": "task.update", "id": item.ID, "value": value})
		}
		if v, ok := body["depends_on"]; ok {
			operations = append(operations, Object{"op": "task.depends.set", "id": item.ID, "depends_on": v})
		}
	default:
		return nil, false, nil
	}
	if len(operations) == 0 {
		return nil, false, nil
	}
	evaluation, e := EvaluateEdit(s, target, Object{
		"reason":     "Preview proposed impact.",
		"operations": operations,
	}, nil)
	if e != nil {
		return nil, true, e
	}
	affected := []string{item.ID}
	if impact := objectValue(evaluation.Result["impact"]); impact != nil {
		affected = append(affected, arr(impact, "affected_ids")...)
	}
	affected = unique(affected)
	running, completed := []string{}, []string{}
	tasks, workstreams := []string{}, []string{}
	for _, id := range affected {
		i := s.Items[id]
		if i == nil {
			continue
		}
		if i.Kind == "task" {
			tasks = append(tasks, id)
		} else if i.Kind == "workstream" {
			workstreams = append(workstreams, id)
		}
		if run := s.Current(id); run != nil {
			running = append(running, run.ID)
		}
		if i.State == "done" {
			completed = append(completed, id)
		}
	}
	return Object{
		"target_ids":              []string{item.ID},
		"affected_ids":            affected,
		"affected_task_ids":       tasks,
		"affected_workstream_ids": workstreams,
		"blockers":                []Object{},
		"running_ids":             unique(running),
		"completed_ids":           unique(completed),
		"allowed":                 true,
	}, true, nil
}

func (store Store) Query(ctx context.Context, q Query) (Object, *protocol.Error) {
	for attempt := 0; ; attempt++ {
		out, e := store.query(ctx, q)
		if ctx.Err() != nil {
			return nil, protocol.ContextError(ctx.Err())
		}
		if attempt == 0 && e != nil && e.Code == "revision_conflict" && q.Options["cursor"] == "" {
			continue
		}
		return out, e
	}
}

func (store Store) query(ctx context.Context, q Query) (Object, *protocol.Error) {
	if ctx.Err() != nil {
		return nil, protocol.ContextError(ctx.Err())
	}
	if path, present := q.Options["query-cache-dir"]; present {
		var e *protocol.Error
		store, e = store.withQueryCache(path)
		if e != nil {
			return nil, e
		}
	}
	kind, cmd := queryKindCommand(q.Command)
	if cmd == "current" {
		dir := q.Options["dir"]
		if dir == "" {
			dir = "."
		}
		canonical, err := location.Canonical(dir)
		if err != nil {
			return nil, failure("invalid_argument", "Cannot resolve directory.")
		}
		options := map[string]string{}
		for k, v := range q.Options {
			options[k] = v
		}
		options["dir"] = canonical
		q.Options = options
	}
	if pagedQueryCommand(cmd) {
		if _, err := collectionquery.Parse(NavigationDefinition(q.Command), q.Options, q.ListOptions); err != nil {
			return nil, failure("invalid_argument", err.Error()+".")
		}
	}
	limit, limitErr := positive(q.Options, "limit", 50, 200)
	if limitErr != nil {
		return nil, limitErr
	}
	if cursor := q.Options["cursor"]; cursor != "" {
		if cmd == "tree" {
			return store.graphCursorFast(ctx, q, kind, limit)
		}
		if pagedQueryCommand(cmd) {
			return store.pageCursorFast(q, limit)
		}
	}

	var s *State
	var e *protocol.Error
	if value := q.Options["at-revision"]; value != "" {
		if q.Command != "workstream plan show" {
			return nil, failure("invalid_argument", "at-revision is available for workstream plan show.")
		}
		revision, err := strconv.Atoi(value)
		if err != nil {
			return nil, failure("invalid_argument", "Provide a numeric revision.")
		}
		s, e = store.readRevision(ctx, revision)
	} else {
		s, e = store.ReadCurrent(ctx)
		if e == nil && cmd == "context" && !s.historyComplete {
			s, e = store.readState(ctx, true, maintenance.ProfileQuery)
		}
	}
	if e != nil {
		return nil, e
	}
	name := q.cursorProfile(store.Profile)
	out := Object{"profile": name, "revision": s.Revision}
	if pagedQueryCommand(cmd) && (q.Target != "" && !validID(q.Target) ||
		q.Options["workstream"] != "" && !validID(q.Options["workstream"]) ||
		q.Options["task"] != "" && !validID(q.Options["task"])) {
		q.referenceFingerprint = queryFingerprint(name, q, store.Directory)
	}
	if q.Target != "" && !validID(q.Target) {
		targetKind := kind
		if cmd == "checkpoint list" {
			targetKind = "run"
		}
		q.Target, e = s.resolveReference(ctx, targetKind, q.Target)
		if e != nil {
			return nil, e
		}
	}
	for _, field := range []string{"workstream", "task"} {
		if input := q.Options[field]; input != "" && !validID(input) {
			id, condition := s.resolveReference(ctx, field, input)
			if condition != nil {
				return nil, condition
			}
			q.Options = maps.Clone(q.Options)
			q.Options[field] = id
		}
	}
	s.prepareReads()
	var item *Item
	if q.Target != "" && q.Command != "checkpoint list" {
		item, e = s.Get(q.Target, kind)
		if e != nil {
			return nil, e
		}
	}
	if item == nil && contains([]string{"show", "spec show", "plan show", "check", "impact", "context", "export"}, cmd) {
		return nil, failure("invalid_argument", "Provide a target UUID.")
	}
	if item != nil && kind == "workstream" && contains([]string{"show", "plan show", "context", "check"}, cmd) {
		s.assessments = s.assessTargets([]string{item.ID})
	}
	// Tokens belong to an observed current read, never to stored mutation
	// receipts, exported history or a historical projection.
	view := func(i *Item) Object {
		v := s.View(i)
		if cmd != "export" && q.Options["at-revision"] == "" {
			if token := s.editTokenAt(i.ID, s.Revision); token != "" {
				v["edit_token"] = token
			}
		}
		return v
	}
	if item != nil && q.Options["at-revision"] == "" && contains([]string{"show", "context", "spec show", "plan show", "check", "impact"}, cmd) {
		if token := s.editTokenAt(item.ID, s.Revision); token != "" {
			out["edit_token"] = token
		}
	}
	items := []any{}
	switch cmd {
	case "show":
		out["item"] = view(item)
		if kind == "validation" {
			out["bases"] = item.Props["bases"]
			out["records"] = item.Props["records"]
		}
		return out, nil
	case "spec show", "plan show":
		name := strings.Fields(cmd)[0]
		out["item"] = item.Props[name]
		out["title"] = item.Title
		if name == "plan" {
			out["documents"] = Object{"spec": item.Props["spec"], "plan": item.Props["plan"]}
			order := []string{}
			for _, id := range s.definition(item.ID).Order {
				if s.Included(s.Items[id]) {
					order = append(order, id)
				}
			}
			for _, task := range s.List("task") {
				if task.Workstream == item.ID && s.Included(task) && !contains(order, task.ID) {
					order = append(order, task.ID)
				}
			}
			out["task_order"] = order
			members := []Object{}
			for _, t := range s.List("task") {
				if t.Workstream == item.ID && s.Included(t) {
					members = append(members, view(t))
				}
			}
			out["tasks"] = members
			references := []Object{}
			for _, id := range arr(objectValue(item.Props["plan"]), "validation_ids") {
				if validation := s.Items[id]; validation != nil && validation.Kind == "validation" {
					references = append(references, Object{"id": validation.ID, "title": validation.Title})
				}
			}
			out["validations"] = references
		}
		return out, nil
	case "check":
		issues := s.Check(item)
		out["valid"] = len(issues) == 0
		out["issues"] = issues
		out["closable"] = s.CanClose(item) == nil
		out["execution_ready"] = false
		out["blockers"] = s.Assessment(item.ID).Blockers
		for _, task := range s.List("task") {
			if task.Workstream == item.ID && s.CanClaim(task.ID) {
				out["execution_ready"] = true
			}
		}
		return out, nil
	case "impact":
		impact := s.Impact(item.ID)
		if q.Body != nil {
			fields := []string{"title", "description", "depends_on"}
			if kind == "task" {
				fields = append(fields, "workstream_id", "acceptance", "acceptance_keys")
			}
			if e := validateBody(&Definition{Action: "preview", Fields: fields}, q.Body); e != nil {
				return nil, e
			}
			if id := str(q.Body, "workstream_id"); id != "" {
				if _, e := s.Get(id, "workstream"); e != nil {
					return nil, e
				}
			}
			if kind == "task" && item.Workstream == "" && len(arr(q.Body, "acceptance_keys")) > 0 {
				return nil, failure("invalid_argument", "Independent task cannot reference workstream acceptance.")
			}
			if evaluated, handled, e := proposedEditImpact(s, item, kind, q.Body); e != nil {
				return nil, e
			} else if handled {
				impact = evaluated
			} else if _, ok := q.Body["depends_on"]; ok {
				preview := s.clone()
				candidate := preview.Items[item.ID]
				if e := preview.checkEdges(candidate, arr(q.Body, "depends_on")); e != nil {
					return nil, e
				}
				candidate.Depends = arr(q.Body, "depends_on")
				impact = preview.Impact(candidate.ID)
			}
			if kind == "task" && item.Workstream == "" && item.State != "open" {
				blockers, _ := impact["blockers"].([]Object)
				code := "canceled"
				message := "Reopen the canceled task before changing its definition."
				if item.State == "done" {
					code = "completed"
					message = "Reopen the completed task before changing its definition."
					impact["completed_ids"] = unique(append(arr(impact, "completed_ids"), item.ID))
				}
				impact["blockers"] = append(blockers, Object{"code": code, "target_id": item.ID, "message": message})
				impact["allowed"] = false
			}
			out["proposed_changes"] = q.Body
			if action := impactAction(kind, q.Body); action != "" && impact["allowed"] == true && s.observation != nil {
				out["apply_token"] = s.previewToken(Request{Action: action, Target: item.ID, Body: q.Body}, s.Revision, impact)
			}
		}
		for k, v := range impact {
			out[k] = v
		}
		return out, nil
	case "tree":
		direction, depth, e := graphOptions(q.Options)
		if e != nil {
			return nil, e
		}
		for k, v := range s.Tree(kind, q.Target, q.Options["workstream"], direction, depth, limit) {
			out[k] = v
		}
		out["cursor"] = nil
		if out["truncated"] == true {
			token := q.Options["cursor"]
			if token == "" {
				if e := store.prepareQueryCache(); e != nil {
					return nil, store.queryCacheError(q, "create_query_cache", e)
				}
				token = ID()
				snapshot := s.graphSnapshot(name, kind)
				if e := store.writeGraphCache(ctx, token+".json", snapshot); e != nil {
					return nil, store.queryCacheError(q, "write_query_cache", e)
				}
				store.pruneQueryCaches(ctx)
			}
			out["cursor"] = token
		}
		return out, nil
	case "next":
		out["item"] = nil
		out["reason"] = "No ready task."
		for _, t := range s.List("task") {
			if q.Options["workstream"] != "" && t.Workstream != q.Options["workstream"] {
				continue
			}
			if s.CanClaim(t.ID) {
				out["item"] = view(t)
				out["reason"] = "Oldest ready task."
				break
			}
		}
		return out, nil
	case "context", "export":
		itemView := view(item)
		out["item"] = itemView
		out["documents"] = Object{}
		out["tasks"] = []any{}
		out["validations"] = []any{}
		history := []Event{}
		ids := map[string]bool{item.ID: true}
		w := item
		if item.Kind == "task" {
			w = s.Items[item.Workstream]
		}
		if w != nil {
			if cmd == "context" && item.Kind == "task" {
				if token := s.editTokenAt(w.ID, s.Revision); token != "" {
					out["workstream_edit_token"] = token
				}
			}
			out["documents"] = Object{"spec": w.Props["spec"], "plan": w.Props["plan"]}
			ids[w.ID] = true
		}
		ts, vs := []any{}, []any{}
		for _, t := range s.List("task") {
			if t.ID == item.ID || item.Kind == "workstream" && t.Workstream == item.ID {
				ts = append(ts, view(t))
				ids[t.ID] = true
			}
		}
		for _, v := range s.List("validation") {
			if owner := s.owner(v); owner != nil && ids[owner.ID] {
				vs = append(vs, view(v))
				ids[v.ID] = true
			}
		}
		if cmd == "context" {
			history = s.recentHistory(ids)
		} else {
			history, e = s.exportEvents(ctx, ids)
			if e != nil {
				return nil, e
			}
		}
		out["tasks"] = ts
		out["validations"] = vs
		out["history"] = history
		out["truncated"] = false
		if cmd == "context" {
			responseSize, marshalErr := contextResponseSize(out)
			if marshalErr != nil {
				return nil, storageErrorAt("encode_response", "task_context", marshalErr)
			}
			if responseSize > contextResponseMax {
				out["documents"] = Object{}
				out["history"] = []Event{}
				out["tasks"] = []any{}
				out["validations"] = []any{}
				out["truncated"] = true
				out["omitted_ids"] = []string{item.ID}
				responseSize, marshalErr = contextResponseSize(out)
				if marshalErr != nil {
					return nil, storageErrorAt("encode_response", "task_context", marshalErr)
				}
				if responseSize > contextResponseMax {
					out["item"] = compactContextItem(itemView)
					responseSize, marshalErr = contextResponseSize(out)
					if marshalErr != nil || responseSize > contextResponseMax {
						return nil, storageError()
					}
				}
			}
		}
		return out, nil
	case "current":
		dir := q.Options["dir"]
		if dir == "" {
			dir = "."
		}
		dir, err := location.Canonical(dir)
		if err != nil {
			return nil, failure("invalid_argument", "Cannot resolve directory.")
		}
		for _, r := range s.Runs {
			if currentRunInDirectory(r, dir) && (q.Options["task"] == "" || q.Options["task"] == r.TaskID) {
				item := s.Items[r.TaskID]
				if ws := q.Options["workstream"]; ws != "" && (item == nil || item.Workstream != ws) {
					continue
				}
				view := Object{}
				body, _ := r.MarshalJSON()
				_ = json.Unmarshal(body, &view)
				if item != nil {
					view["workstream_id"] = item.Workstream
				}
				items = append(items, view)
			}
		}
		sort.Slice(items, func(i, j int) bool {
			return str(items[i].(Object), "started_at") < str(items[j].(Object), "started_at")
		})
	case "checkpoint list":
		if s.Runs[q.Target] == nil {
			return nil, failure("not_found", "Run does not exist.")
		}
		return store.historyPage(ctx, q, out, s, limit, func(row historyRow) bool {
			return row.Run == q.Target && contains([]string{"run.synced", "run.checkpointed", "run.released", "task.completed"}, row.Action)
		})
	case "history":
		ids := map[string]bool{q.Target: true}
		workstreamIDs := map[string]bool{}
		if ws := q.Options["workstream"]; ws != "" {
			w := s.Items[ws]
			if w == nil || w.Kind != "workstream" {
				return nil, failure("not_found", "Workstream does not exist.")
			}
			workstreamIDs[ws] = true
			for _, t := range s.List("task") {
				if t.Workstream == ws {
					workstreamIDs[t.ID] = true
				}
			}
			for _, v := range s.List("validation") {
				if owner := s.owner(v); owner != nil && workstreamIDs[owner.ID] {
					workstreamIDs[v.ID] = true
				}
			}
		}
		if item != nil {
			for _, t := range s.List("task") {
				if item.Kind == "workstream" && t.Workstream == item.ID {
					ids[t.ID] = true
				}
			}
			for _, v := range s.List("validation") {
				if o := s.owner(v); o != nil && ids[o.ID] {
					ids[v.ID] = true
				}
			}
		}
		return store.historyPage(ctx, q, out, s, limit, func(row historyRow) bool {
			return (q.Target == "" || row.touches(ids)) && (len(workstreamIDs) == 0 || row.touches(workstreamIDs))
		})
	case "list":
		states := queryStates(q)
		scope, completion := q.Options["scope"], q.Options["completion"]
		if scope != "" && (!contains([]string{"included", "removed", "all"}, scope) || kind == "workstream") {
			return nil, failure("invalid_argument", "Use included, removed, or all scope for tasks and validations.")
		}
		if completion != "" && (!contains([]string{"none", "current", "stale", "all"}, completion) || kind == "validation") {
			return nil, failure("invalid_argument", "Use none, current, stale, or all completion for tasks and workstreams.")
		}
		allowed := []string{"open", "done", "canceled", "all"}
		if kind == "workstream" {
			allowed = []string{"draft", "active", "done", "canceled", "all"}
		}
		for _, state := range states {
			if !contains(allowed, state) {
				return nil, failure("invalid_argument", "Invalid state filter.")
			}
		}
		if kind == "workstream" && len(states) > 0 && !contains(states, "all") {
			targets := []string{}
			for _, i := range s.Items {
				if i.Kind == kind && contains(states, i.State) {
					targets = append(targets, i.ID)
				}
			}
			s.assessments = s.assessTargets(targets)
		}
		for _, i := range s.List(kind) {
			included := s.Included(i)
			if kind != "workstream" && ((scope == "" || scope == "included") && !included || scope == "removed" && included) {
				continue
			}
			if len(states) > 0 && !contains(states, "all") && !contains(states, i.State) {
				continue
			}
			if ws := q.Options["workstream"]; ws != "" {
				itemWorkstream := i.Workstream
				if kind == "validation" {
					itemWorkstream = s.validationWorkstream(i)
				}
				if itemWorkstream != ws {
					continue
				}
			}
			status := s.Assessment(i.ID).CompletionStatus
			if completion != "" && completion != "all" && status != completion {
				continue
			}
			if len(states) == 0 && completion == "" && scope == "" && (i.State == "done" && status != "stale" || i.State == "canceled") {
				continue
			}
			items = append(items, view(i))
		}
	default:
		return nil, failure("invalid_argument", "Unknown task query.")
	}
	items, e = filterNavigation(q, items)
	if e != nil {
		return nil, e
	}
	return store.pageWithContext(ctx, q, out, items, limit)
}

func (s Store) page(q Query, out Object, items []any, limit int) (Object, *protocol.Error) {
	return s.pageWithContext(context.Background(), q, out, items, limit)
}

func (s Store) pageWithContext(ctx context.Context, q Query, out Object, items []any, limit int) (Object, *protocol.Error) {
	return s.pageSource(ctx, q, out, items[:min(limit, len(items))], len(items), func(start, end int) ([]any, error) { return items[start:end], nil })
}

func (s Store) pageSource(ctx context.Context, q Query, out Object, first []any, total int, source pageSource) (Object, *protocol.Error) {
	if e := protocol.ContextError(ctx.Err()); e != nil {
		return nil, e
	}
	if q.Options["cursor"] != "" {
		return nil, failure("cursor_invalid", "Start a new query.")
	}
	name := q.cursorProfile(s.Profile)
	fp := queryFingerprint(name, q, s.Directory)
	dir := s.Cache
	if dir == "" {
		dir = filepath.Join(s.Directory, "cache")
	}
	snapshot := Snapshot{Projection: ProjectionVersion, Fingerprint: fp, Expires: time.Now().Add(retention.QuerySnapshotTTL), Revision: num(out, "revision")}
	end := len(first)
	out["items"] = first
	out["next_cursor"] = nil
	if end < total {
		if e := s.prepareQueryCache(); e != nil {
			return nil, s.queryCacheError(q, "create_query_cache", e)
		}
		token := ID()
		if e := streamQueryCache(ctx, filepath.Join(dir, token+".json"), name, snapshot, total, source); e != nil {
			return nil, s.queryCacheError(q, "write_query_cache", e)
		}
		s.pruneQueryCaches(ctx)
		out["next_cursor"] = token + ":" + strconv.Itoa(end)
	}
	return out, nil
}
