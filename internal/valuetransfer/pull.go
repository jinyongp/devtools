package valuetransfer

import (
	"context"
	"errors"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/valuesync"
)

// PullRequest selects what to copy from the provider into one environment.
type PullRequest struct {
	Env       string
	Place     Place
	Keys      []string
	All       bool
	Overwrite bool
	Preview   bool
	// Variables become variables when they are new. The provider does not know
	// the difference, so every other new key becomes a secret.
	Variables []string
	// Declared names variables that the project configuration requires. Unlike
	// Variables, they need not exist at the provider.
	Declared map[string]bool
}

// Pull copies values from the provider into the vault. It reads the provider
// without holding any lock, and decides again when the vault changed in the
// meantime. Nothing is saved when a key blocks the command.
func Pull(ctx context.Context, store Store, provider valuesync.Source, r PullRequest) (Result, error) {
	for {
		// Every repetition follows a transfer that another command finished.
		result, err := pullOnce(ctx, store, provider, r)
		if !errors.Is(err, errSuperseded) {
			return result, err
		}
	}
}

func pullOnce(ctx context.Context, store Store, provider valuesync.Source, r PullRequest) (Result, error) {
	// The vault comes first: a locked vault must stop before the network.
	state, failure := store.ReadSync(ctx, r.Env)
	if failure != nil {
		return Result{}, failure
	}
	link, created, err := connect(ctx, provider, state.Links, r.Env, r.Place)
	if err != nil {
		return Result{}, err
	}
	done := progress.Begin(ctx, "Reading values from "+provider.Title())
	remote, err := provider.Read(ctx, link.Remote, false)
	done()
	if err != nil {
		return Result{}, &RemoteError{Remote: link.Remote, Err: err}
	}
	result := Result{Remote: link.Remote, LinkCreated: created && !r.Preview, Applicable: true}
	if r.Preview {
		result.Items, err = r.plan(link, state, remote)
		var blocked *BlockedError
		if errors.As(err, &blocked) && conflictsOnly(blocked.Items) {
			result.Applicable, err = false, nil
		}
		return result, err
	}
	var stopped error
	_, failure = store.UpdateSync(ctx, r.Env, func(state *values.SyncState, editor *values.Editor) *protocol.Error {
		target, err := current(&state.Links, link, created)
		if err == nil {
			result.Items, err = r.plan(*target, *state, remote)
		}
		if stopped = err; err != nil {
			return errStopped
		}
		for _, item := range result.Items {
			if item.Action == valuesync.Add || item.Action == valuesync.Update {
				if _, failure := editor.Set(item.Kind, item.Key, r.Env, remote[item.Key].Text); failure != nil {
					return failure
				}
			}
		}
		record(target, result.Items, func(key string) string { return remote[key].Text })
		return nil
	})
	if stopped != nil {
		return Result{}, stopped
	}
	if failure != nil {
		return Result{}, failure
	}
	result.Changed = created || changes(result.Items)
	return result, nil
}

// errStopped ends the update. The caller returns the real cause instead.
var errStopped = protocol.NewError("sync_conflict", "The transfer was stopped.", 3, nil)

func (r PullRequest) plan(link valuesync.Link, state values.SyncState, remote map[string]valuesync.RemoteValue) ([]Item, error) {
	request := valuesync.Request{Operation: valuesync.Pull, Keys: r.Keys, All: r.All, Overwrite: r.Overwrite, Unusable: map[string]valuesync.Reason{}}
	if r.All || len(r.Keys) > 0 {
		request.Operation = valuesync.PullKey
	}
	stored, offered := map[string]string{}, map[string]string{}
	for key, value := range state.Values {
		stored[key] = value.Text
	}
	for key, value := range remote {
		offered[key] = value.Text
		switch {
		case !values.ValidKey(key):
			request.Unusable[key] = valuesync.InvalidName
		case !values.ValidText(value.Text):
			request.Unusable[key] = valuesync.InvalidValue
		case value.Hidden:
			request.Unusable[key] = valuesync.ValueHidden
		}
	}
	variables := map[string]bool{}
	for key := range r.Declared {
		variables[key] = true
	}
	var unknown []Item
	for _, key := range r.Variables {
		variables[key] = true
		if _, ok := remote[key]; !ok {
			// A mistyped name would silently store the intended key as a secret.
			unknown = append(unknown, item(key, state, variables, valuesync.Decide(valuesync.PullKey, link.Observe(key, text(stored, key), nil), false)))
		}
	}
	if unknown != nil {
		return nil, &BlockedError{Remote: link.Remote, Items: unknown}
	}
	decided, blocked := valuesync.Plan(request, link, stored, offered)
	items := make([]Item, 0, len(decided))
	for _, decision := range decided {
		items = append(items, item(decision.Key, state, variables, decision.Decision))
	}
	if blocked {
		return items, &BlockedError{Remote: link.Remote, Items: blockedItems(items)}
	}
	return items, nil
}

// item adds the kind that the key has, or would get.
func item(key string, state values.SyncState, variables map[string]bool, d valuesync.Decision) Item {
	kind, exists := state.Kinds[key]
	if !exists {
		kind = values.Secret
		if variables[key] {
			kind = values.Variable
		}
	}
	return Item{Key: key, Kind: kind, State: d.State, Action: d.Action, Reason: d.Reason, record: d.Record}
}

func text(stored map[string]string, key string) *string {
	if value, ok := stored[key]; ok {
		return &value
	}
	return nil
}

func conflictsOnly(items []Item) bool {
	for _, item := range items {
		if item.Action != valuesync.Stop {
			return false
		}
	}
	return true
}

func changes(items []Item) bool {
	for _, item := range items {
		if item.Action != valuesync.Unchanged && item.Action != valuesync.Skip {
			return true
		}
	}
	return false
}
