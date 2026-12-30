package valuetransfer

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/valuesync"
)

// LinkStatus compares the vault with the last sync of one link.
type LinkStatus struct {
	Provider     string           `json:"provider"`
	Env          string           `json:"env"`
	Remote       valuesync.Remote `json:"remote"`
	LastSyncedAt time.Time        `json:"last_synced_at"`
	Keys         []KeyStatus      `json:"keys"`
}

type KeyStatus struct {
	Key   string          `json:"key"`
	Kind  values.Kind     `json:"kind"`
	State valuesync.State `json:"state"`
}

// Status describes links without asking any provider. While the vault is
// locked the shared keys stay unknown, and locked explains how to unlock it.
func Status(ctx context.Context, store Store, links []valuesync.Summary, kinds map[string]values.Kind) (result []LinkStatus, locked, failure *protocol.Error) {
	result = []LinkStatus{}
	for _, link := range links {
		status := LinkStatus{Provider: link.Provider, Env: link.Env, Remote: link.Remote, LastSyncedAt: time.Unix(link.LastSyncedAt, 0).UTC(), Keys: []KeyStatus{}}
		add := func(key string, state valuesync.State) {
			kind := kinds[key]
			if kind == "" {
				kind = values.Secret
			}
			status.Keys = append(status.Keys, KeyStatus{Key: key, Kind: kind, State: state})
		}
		var state values.SyncState
		if locked == nil {
			state, failure = store.ReadSync(ctx, link.Env)
			switch {
			case failure == nil:
			case failure.Code == "vault_locked":
				locked = failure
			default:
				return nil, nil, failure
			}
		}
		if locked != nil {
			for _, key := range link.Keys {
				add(key, valuesync.Unknown)
			}
			result = append(result, status)
			continue
		}
		current := state.Links.Find(link.Provider, link.Env)
		if current == nil {
			continue // unlinked since the links were listed
		}
		keys := maps.Clone(current.Records)
		for key := range state.Values {
			keys[key] = valuesync.Fingerprint{}
		}
		kinds = state.Kinds
		for _, key := range slices.Sorted(maps.Keys(keys)) {
			stored, present := state.Values[key]
			record, shared := current.Records[key]
			switch {
			case !shared:
				add(key, valuesync.VaultOnly)
			case !present:
				add(key, valuesync.VaultDeleted)
			case valuesync.FingerprintOf(stored.Text) == record:
				add(key, valuesync.NoChange)
			default:
				add(key, valuesync.VaultChanged)
			}
		}
		result = append(result, status)
	}
	return result, locked, nil
}

// Unlinked describes what stopped being shared.
type Unlinked struct {
	Remote *valuesync.Remote // nil without a link
	Whole  bool              // the link itself is gone, not only some keys
	Items  []Item
	// Discarded is set when the record of all links could not be read. The
	// links of every environment are gone with it.
	Discarded bool
}

// Unlink forgets the link of env, or stops sharing only the named keys. No
// value changes, and the provider is not asked.
func Unlink(ctx context.Context, store Store, provider, env string, keys []string) (result Unlinked, err error) {
	_, release, err := begin(ctx, store, env, false)
	var unreadable *protocol.Error
	if len(keys) == 0 && errors.As(err, &unreadable) && values.LinksUnreadable(unreadable) {
		if result.Discarded, err = discard(ctx, store); err == nil {
			_, release, err = begin(ctx, store, env, false)
		}
	}
	if err != nil {
		return result, err
	}
	defer release()
	var stopped error
	_, failure := store.UpdateSync(ctx, env, func(state *values.SyncState, _ *values.Editor) *protocol.Error {
		link := state.Links.Find(provider, env)
		if link == nil {
			link = &valuesync.Link{}
		} else {
			remote := link.Remote
			result.Remote = &remote
		}
		request := valuesync.Request{Operation: valuesync.Unlink, Keys: keys}
		if len(keys) == 0 {
			request.Keys = slices.Collect(maps.Keys(link.Records))
		}
		stored := map[string]string{}
		for key, value := range state.Values {
			stored[key] = value.Text
		}
		decided, blocked := valuesync.Plan(request, *link, stored, nil)
		result.Items, result.Whole = nil, len(keys) == 0
		for _, decision := range decided {
			next := item(decision.Key, *state, nil, decision.Decision)
			if next.Reason == valuesync.NotInVault {
				next.State = valuesync.VaultDeleted // the provider was not asked
			}
			result.Items = append(result.Items, next)
		}
		if result.Whole {
			state.Links = state.Links.Without(func(l valuesync.Link) bool { return l.Provider == provider && l.Env == env })
			return nil
		}
		if blocked {
			failed := &BlockedError{Items: blockedItems(result.Items)}
			if result.Remote != nil {
				failed.Remote = *result.Remote
			}
			stopped = failed
			return stopUpdate()
		}
		for _, item := range result.Items {
			delete(link.Records, item.Key)
		}
		return nil
	})
	if stopped != nil {
		return Unlinked{}, stopped
	}
	if failure != nil {
		return Unlinked{}, failure
	}
	return result, nil
}

func discard(ctx context.Context, store Store) (bool, error) {
	release, failure := store.LockSync(ctx)
	if failure != nil {
		return false, failure
	}
	defer release()
	discarded, failure := store.DiscardLinks(ctx)
	if failure != nil {
		return false, failure
	}
	return discarded, nil
}
