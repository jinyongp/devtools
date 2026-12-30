package valuetransfer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/valuesync"
)

// PushRequest selects what to copy from one environment to the provider, or
// what to delete there.
type PushRequest struct {
	Env       string
	Place     Place
	Keys      []string
	All       bool
	Delete    []string
	Overwrite bool
	Preview   bool
	Guide     Guide // nil when nobody can answer
}

// UnsupportedError names the keys that the provider would not keep as they
// are. Nothing changed.
type UnsupportedError struct {
	Remote valuesync.Remote
	Items  []Item
}

func (e *UnsupportedError) Error() string { return "unsupported values" }

// PushError reports a push that stopped after it began to change the provider.
type PushError struct {
	Remote  valuesync.Remote
	Deletes bool
	Done    []string // confirmed changes, which are also recorded
	Pending []string // unchanged keys
	Unknown []string // keys that may have changed
	Err     error
}

func (e *PushError) Error() string { return "push stopped: " + e.Err.Error() }
func (e *PushError) Unwrap() error { return e.Err }

// UnrecordedError means that the provider changed but the vault could not
// remember it. The next push finds both sides equal and records them.
type UnrecordedError struct {
	Remote valuesync.Remote
	Err    error
}

func (e *UnrecordedError) Error() string { return "unrecorded push: " + e.Err.Error() }
func (e *UnrecordedError) Unwrap() error { return e.Err }

// Push copies values from the vault to the provider. Nothing is sent when a
// key blocks the command.
func Push(ctx context.Context, store Store, provider valuesync.Provider, r PushRequest) (Result, error) {
	state, release, err := begin(ctx, store, r.Env, r.Preview)
	if err != nil {
		return Result{}, err
	}
	defer release()
	link, created, err := connect(ctx, provider, r.Guide, state.Links, r.Env, r.Place)
	if err != nil {
		return Result{}, err
	}
	for attempt := 1; ; attempt++ {
		done := progress.Begin(ctx, "Reading values from "+provider.Title())
		remote, err := readRemote(ctx, provider, link.Remote, true)
		done()
		if err != nil {
			return Result{}, &RemoteError{Remote: link.Remote, Linked: !created, Err: err}
		}
		result := Result{Remote: link.Remote, LinkCreated: created && !r.Preview, Applicable: true}
		result.Items, err = r.plan(link, state, remote, provider.Unsupported)
		var blocked *BlockedError
		if r.Preview && errors.As(err, &blocked) && conflictsOnly(blocked.Items) {
			result.Applicable, err = false, nil
		}
		if r.Preview || err != nil {
			return result, err
		}
		transfer := outgoing{provider: provider, remote: link.Remote, state: state, before: remote}
		stopped := transfer.send(ctx, result.Items)
		if stopped != nil && len(stopped.Done)+len(stopped.Unknown) == 0 {
			switch {
			case !errors.Is(stopped, valuesync.ErrMoved):
				return Result{}, &RemoteError{Remote: link.Remote, Linked: !created, Err: stopped.Err}
			case attempt < 3:
				continue // the provider changed since it was read, so decide again
			}
			return Result{}, stopped
		}
		kept := result.Items
		if stopped != nil {
			kept = slices.DeleteFunc(slices.Clone(kept), func(item Item) bool { return !slices.Contains(stopped.Done, item.Key) })
		}
		// What the provider already has must be remembered after a cancellation too.
		saving, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		failure := saveLink(saving, store, r.Env, link, created, kept, func(key string) string { return state.Values[key].Text })
		cancel()
		result.Changed = created || changes(result.Items)
		switch {
		case stopped != nil:
			return Result{}, stopped
		case failure != nil && slices.ContainsFunc(result.Items, func(item Item) bool { return sends(item.Action) }):
			return Result{}, &UnrecordedError{Remote: link.Remote, Err: failure}
		case failure != nil:
			return Result{}, failure
		}
		return result, nil
	}
}

// saveLink records what both sides now hold without changing any value.
func saveLink(ctx context.Context, store Store, env string, link valuesync.Link, created bool, items []Item, synced func(string) string) error {
	var stopped error
	_, failure := store.UpdateSync(ctx, env, func(state *values.SyncState, _ *values.Editor) *protocol.Error {
		target, err := current(&state.Links, link, created)
		if stopped = err; err != nil {
			return stopUpdate()
		}
		record(target, items, synced)
		return nil
	})
	if stopped != nil {
		return stopped
	}
	if failure != nil {
		return failure
	}
	return nil
}

func (r PushRequest) plan(link valuesync.Link, state values.SyncState, remote map[string]valuesync.RemoteValue, unsupported func(string) valuesync.Reason) ([]Item, error) {
	request := valuesync.Request{Operation: valuesync.Push, Keys: r.Keys, All: r.All, Overwrite: r.Overwrite, Unusable: map[string]valuesync.Reason{}}
	switch {
	case len(r.Delete) > 0:
		request.Operation, request.Keys = valuesync.PushDelete, r.Delete
	case r.All || len(r.Keys) > 0:
		request.Operation = valuesync.PushKey
	}
	stored, offered := map[string]string{}, map[string]string{}
	for key, value := range remote {
		offered[key] = value.Text
		if value.Hidden {
			request.Unusable[key] = valuesync.ValueHidden
		}
	}
	// refuse explains why this key cannot go to the provider.
	refuse := func(key string) valuesync.Reason {
		value, there := state.Values[key], remote[key]
		switch {
		case there.Imported:
			return valuesync.Imported
		case request.Operation == valuesync.PushDelete:
			return ""
		case there.Reference:
			return valuesync.RemoteReference
		case value.ExpiresAt != nil && *value.ExpiresAt <= time.Now().Unix():
			return valuesync.Expired
		}
		return unsupported(value.Text)
	}
	for key, value := range state.Values {
		stored[key] = value.Text
		_, shared := link.Records[key]
		if there, exists := remote[key]; !r.All || shared || exists && (there.Hidden || there.Text == value.Text) {
			continue
		}
		// Nobody named this key, so one that cannot be pushed is left out.
		if reason := refuse(key); reason != "" {
			request.Unusable[key] = reason
		}
	}
	decided, blocked := valuesync.Plan(request, link, stored, offered)
	items, refused := make([]Item, 0, len(decided)), []Item{}
	for _, decision := range decided {
		next := item(decision.Key, state, nil, decision.Decision)
		if sends(next.Action) {
			if next.Reason = refuse(next.Key); next.Reason != "" {
				refused = append(refused, next)
			}
		}
		if next.Reason == valuesync.NotInVault && state.Inherited[next.Key] {
			next.Reason = valuesync.Inherited
		}
		items = append(items, next)
	}
	if blocked {
		return items, &BlockedError{Remote: link.Remote, Items: blockedItems(items)}
	}
	if len(refused) > 0 {
		return items, &UnsupportedError{Remote: link.Remote, Items: refused}
	}
	return items, nil
}

func sends(action valuesync.Action) bool {
	return action == valuesync.Add || action == valuesync.Update || action == valuesync.Delete
}

// outgoing sends the changes of one push.
type outgoing struct {
	provider valuesync.Provider
	remote   valuesync.Remote
	state    values.SyncState
	before   map[string]valuesync.RemoteValue // what the decisions are based on
}

type batch struct {
	action valuesync.Action
	keys   []string
}

// send changes the provider and confirms the result by reading it again.
func (o outgoing) send(ctx context.Context, items []Item) *PushError {
	var batches []batch
	total := 0
	for _, action := range []valuesync.Action{valuesync.Add, valuesync.Update, valuesync.Delete} {
		var keys []string
		for _, item := range items {
			if item.Action == action {
				keys = append(keys, item.Key)
			}
		}
		total += len(keys)
		for part := range slices.Chunk(keys, valuesync.MaxBatch) {
			batches = append(batches, batch{action, part})
		}
	}
	if total == 0 {
		return nil
	}
	stopped := &PushError{Remote: o.remote, Deletes: batches[0].action == valuesync.Delete}
	batches = o.sendAll(ctx, stopped, batches, total)
	var uncertain []string
	if stopped.Err != nil {
		if errors.Is(stopped.Err, valuesync.ErrMoved) && !stopped.Deletes {
			stopped.Pending = batches[0].keys
		} else {
			uncertain = batches[0].keys
		}
		for _, later := range batches[1:] {
			stopped.Pending = append(stopped.Pending, later.keys...)
		}
	}
	if stopped.Err != nil && ctx.Err() != nil {
		stopped.Unknown, stopped.Err = uncertain, ctx.Err()
		return stopped
	}
	if stopped.Deletes && stopped.Err == nil {
		return nil // a deleted key may still be visible, imported from another place
	}
	reading := progress.Begin(ctx, "Checking the values in "+o.provider.Title())
	var remote map[string]valuesync.RemoteValue
	var err error
	if stopped.Err == nil {
		remote, err = readRemote(ctx, o.provider, o.remote, false)
	} else {
		// Waiting again would not finish the push.
		remote, err = o.provider.Read(ctx, o.remote, stopped.Deletes)
	}
	reading()
	arrived := func(key string) bool { return o.arrived(remote, key, stopped.Deletes) }
	switch {
	case err != nil:
		// The provider accepted the earlier batches, so only this one is open.
		stopped.Unknown = uncertain
	case !stopped.Deletes:
		stopped.Unknown = slices.DeleteFunc(slices.Clone(stopped.Done), arrived)
		stopped.Done = slices.DeleteFunc(stopped.Done, func(key string) bool { return !arrived(key) })
		fallthrough
	default:
		for _, key := range uncertain {
			if arrived(key) {
				stopped.Done = append(stopped.Done, key)
			} else {
				stopped.Pending = append(stopped.Pending, key)
			}
		}
	}
	if len(stopped.Unknown)+len(stopped.Pending) == 0 {
		return nil // everything arrived, even if an answer was lost
	}
	if stopped.Err == nil {
		// Accepted, but the provider now shows something else.
		stopped.Err = &valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.InvalidResponse}
	}
	slices.Sort(stopped.Done)
	slices.Sort(stopped.Pending)
	return stopped
}

// sendAll sends the batches one after another and waits when the provider
// limits requests. It returns the batches that are left when stopped.Err is set.
func (o outgoing) sendAll(ctx context.Context, stopped *PushError, batches []batch, total int) []batch {
	for stalls := 0; len(batches) > 0; {
		next := batches[0]
		if stopped.Err = o.apply(ctx, next, len(stopped.Done), total); stopped.Err == nil {
			stopped.Done, batches, stalls = append(stopped.Done, next.keys...), batches[1:], 0
			continue
		}
		if stalls == maxStalls {
			return batches
		}
		again, err := waitForLimit(ctx, o.provider.Title(), fmt.Sprintf(" (%d/%d)", len(stopped.Done), total), stopped.Err)
		if err != nil {
			stopped.Err = err
		}
		if !again {
			return batches
		}
		// Part of the batch may have arrived, and somebody else had time to
		// change the rest.
		remote, err := readRemote(ctx, o.provider, o.remote, stopped.Deletes)
		if err != nil {
			stopped.Err = err
			return batches
		}
		var left []string
		for _, key := range next.keys {
			if o.arrived(remote, key, stopped.Deletes) {
				stopped.Done, stalls = append(stopped.Done, key), -1
			} else {
				left = append(left, key)
			}
		}
		stalls++
		if batches = batches[1:]; len(left) > 0 {
			batches = append([]batch{{next.action, left}}, batches...)
		}
		for _, later := range batches {
			if slices.ContainsFunc(later.keys, func(key string) bool { return o.moved(remote, key) }) {
				stopped.Err = valuesync.ErrMoved
				return batches
			}
		}
		stopped.Err = nil
	}
	return nil
}

// arrived reports whether the provider holds the result of this push.
func (o outgoing) arrived(remote map[string]valuesync.RemoteValue, key string, deleted bool) bool {
	there, exists := remote[key]
	if deleted {
		return !exists || there.Imported // from another place, under the deleted value
	}
	return exists && there.Text == o.state.Values[key].Text
}

// moved reports whether the provider changed a key that is still to be sent.
func (o outgoing) moved(remote map[string]valuesync.RemoteValue, key string) bool {
	now, exists := remote[key]
	was, existed := o.before[key]
	return exists != existed || now.Text != was.Text
}

func (o outgoing) apply(ctx context.Context, next batch, done, total int) error {
	activity := "Pushing keys to %s (%d/%d)"
	if next.action == valuesync.Delete {
		activity = "Deleting keys from %s (%d/%d)"
	}
	defer progress.Begin(ctx, fmt.Sprintf(activity, o.provider.Title(), done, total))()
	if next.action == valuesync.Delete {
		return o.provider.Delete(ctx, o.remote, next.keys)
	}
	texts := map[string]string{}
	for _, key := range next.keys {
		texts[key] = o.state.Values[key].Text
	}
	if next.action == valuesync.Add {
		return o.provider.Create(ctx, o.remote, texts)
	}
	return o.provider.Update(ctx, o.remote, texts)
}
