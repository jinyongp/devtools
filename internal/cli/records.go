package cli

import (
	"context"
	"strings"

	"github.com/jinyongp/devtools/internal/doctor"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/proxy"
)

// storedRecords reads the stored proxy records for a query. A state that cannot
// be read is unconfirmed, so the query adds nothing about it.
func (a *App) storedRecords(ctx context.Context, streams IO) (proxy.StoredRecords, bool) {
	m, e := a.proxyStore()
	if e != nil {
		return proxy.StoredRecords{}, false
	}
	hm, e := a.hostsManager(ctx, streams)
	if e != nil {
		return proxy.StoredRecords{}, false
	}
	records, e := m.StoredRecords(ctx, hm)
	return records, e == nil
}

func recordCountSchema() map[string]any {
	integer := map[string]any{"type": "integer", "minimum": 0}
	return object(map[string]any{"hosts_owners": integer, "activations": integer}, "hosts_owners", "activations")
}

// remainingRecordFields declares what addRemainingRecords may add to a result.
func remainingRecordFields(fields map[string]any) map[string]any {
	fields["network_records"] = recordCountSchema()
	fields["next_actions"] = arraySchema(remedySchema())
	return fields
}

// addRemainingRecords reports the network records that removed instances left
// behind. Instance commands never remove them, because hosts changes need
// their own reviewed request.
func (a *App) addRemainingRecords(ctx context.Context, streams IO, r Request, out map[string]any, instances []string) {
	if len(instances) == 0 {
		return
	}
	records, ok := a.storedRecords(ctx, streams)
	if !ok {
		return
	}
	count := records.OrphansOf(instances...)
	if count.Total() == 0 {
		return
	}
	out["network_records"] = count
	source := "the removed location"
	if len(instances) > 1 {
		source = "the removed locations"
	}
	out["next_actions"] = []protocol.Remedy{count.Action(source, r.Invocation)}
}

// missingLocationActions offers instance move, then a named prune preview, for
// listed instances whose directory is gone while proxy records name them.
func (a *App) missingLocationActions(ctx context.Context, streams IO, rows []any, r Request) []protocol.Remedy {
	listed := map[string]bool{}
	for _, value := range rows {
		row, _ := value.(map[string]any)
		if row["kind"] == "instance" && row["status"] == proxy.StatusLocationMissing {
			id, _ := row["instance_id"].(string)
			listed[id] = true
		}
	}
	if len(listed) == 0 {
		return nil
	}
	records, ok := a.storedRecords(ctx, streams)
	if !ok {
		return nil
	}
	actions := []protocol.Remedy{}
	for _, location := range records.Missing {
		if !listed[location.InstanceID] {
			continue
		}
		actions = append(actions, location.MoveAction(r.Invocation))
		if !records.Blocked {
			actions = append(actions, location.PruneAction(r.Invocation))
		}
	}
	return actions
}

// orphanedRecordsCheck reports the orphaned records of the project at root. It
// is advisory: nothing about running commands depends on it.
func (a *App) orphanedRecordsCheck(ctx context.Context, streams IO, r Request, profile, root string) *doctor.Check {
	store, e := a.portStore()
	if e != nil {
		return nil
	}
	state, e := store.Read()
	if e != nil {
		return nil
	}
	instance := state.Find(profile, "", root)
	if instance == nil {
		return nil
	}
	records, ok := a.storedRecords(ctx, streams)
	if !ok {
		return nil
	}
	count := records.OrphansOf(instance.ID)
	if count.Total() == 0 {
		return nil
	}
	action := count.Action("removed routes of this project", r.Invocation)
	// The check states the problem and its remedy states the action.
	problem, step, _ := strings.Cut(action.Message, ". ")
	action.Message = step
	check := doctor.NewCheck("proxy_records", "fail", "orphaned_proxy_records", problem+".")
	check.Required = false
	check.Target = map[string]any{"kind": "proxy_records", "name": ""}
	check.Remedies = []protocol.Remedy{action}
	return &check
}

// markUnusedListeners flags listeners that nothing uses. Teardown removes them.
func (a *App) markUnusedListeners(ctx context.Context, streams IO, listeners ...map[string]any) {
	records, ok := a.storedRecords(ctx, streams)
	if !ok {
		return
	}
	unused := records.UnusedListeners()
	for _, listener := range listeners {
		name, _ := listener["name"].(string)
		if unused[name] {
			listener["unused"] = true
		}
	}
}
