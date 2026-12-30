package valuesync

import "sort"

// Request is a pull or push with its options.
type Request struct {
	Operation Operation
	Keys      []string // for operations on named keys
	All       bool     // every key that PullKey or PushKey can copy
	Overwrite bool
}

// Item is the decision for one key.
type Item struct {
	Key string
	Decision
}

// Plan decides every key the request covers, sorted by name. The command must
// apply nothing when blocked is true.
func Plan(r Request, link Link, vaultValues, remoteValues map[string]string) (items []Item, blocked bool) {
	keys := map[string]bool{}
	if r.All || r.Operation == Pull || r.Operation == Push {
		for key := range vaultValues {
			keys[key] = true
		}
		for key := range remoteValues {
			keys[key] = true
		}
		for key := range link.Records {
			keys[key] = true
		}
	} else {
		for _, key := range r.Keys {
			keys[key] = true
		}
	}
	items = make([]Item, 0, len(keys))
	for key := range keys {
		decision := Decide(r.Operation, link.Observe(key, value(vaultValues, key), value(remoteValues, key)), r.Overwrite)
		if r.All && decision.Action == Reject {
			// The key cannot go this way. Nobody named it, so leave it alone.
			decision.Action, decision.Reason = Unchanged, ""
		}
		blocked = blocked || decision.Blocked()
		items = append(items, Item{Key: key, Decision: decision})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
	return items, blocked
}

func value(values map[string]string, key string) *string {
	if text, ok := values[key]; ok {
		return &text
	}
	return nil
}
