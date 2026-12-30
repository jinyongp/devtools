package valuesync

import (
	"fmt"
	"slices"
	"testing"
)

func planText(items []Item) []string {
	var result []string
	for _, item := range items {
		result = append(result, fmt.Sprintf("%s %s", item.Key, item.Action))
	}
	return result
}

func TestPlan(t *testing.T) {
	link := Link{Records: map[string]Fingerprint{"SYNCED": FingerprintOf("a"), "VAULT_NEW": FingerprintOf("a"), "REMOTE_NEW": FingerprintOf("a"), "DROPPED": FingerprintOf("a")}}
	local := map[string]string{"SYNCED": "a", "VAULT_NEW": "b", "REMOTE_NEW": "a", "PRIVATE": "p"}
	remote := map[string]string{"SYNCED": "a", "VAULT_NEW": "a", "REMOTE_NEW": "b", "DROPPED": "a", "ADDED": "n"}
	for name, test := range map[string]struct {
		request Request
		blocked bool
		want    []string
	}{
		"pull":           {Request{Operation: Pull}, false, []string{"ADDED add", "DROPPED unchanged", "PRIVATE unchanged", "REMOTE_NEW update", "SYNCED unchanged", "VAULT_NEW unchanged"}},
		"push":           {Request{Operation: Push}, false, []string{"ADDED unchanged", "DROPPED unchanged", "PRIVATE unchanged", "REMOTE_NEW unchanged", "SYNCED unchanged", "VAULT_NEW update"}},
		"pull key":       {Request{Operation: PullKey, Keys: []string{"REMOTE_NEW", "ADDED"}}, false, []string{"ADDED add", "REMOTE_NEW update"}},
		"push key":       {Request{Operation: PushKey, Keys: []string{"PRIVATE"}}, false, []string{"PRIVATE add"}},
		"push missing":   {Request{Operation: PushKey, Keys: []string{"ADDED"}}, true, []string{"ADDED reject"}},
		"pull all":       {Request{Operation: PullKey, All: true}, true, []string{"ADDED add", "DROPPED add", "PRIVATE unchanged", "REMOTE_NEW update", "SYNCED unchanged", "VAULT_NEW conflict"}},
		"push all":       {Request{Operation: PushKey, All: true}, true, []string{"ADDED unchanged", "DROPPED unchanged", "PRIVATE add", "REMOTE_NEW conflict", "SYNCED unchanged", "VAULT_NEW update"}},
		"push all force": {Request{Operation: PushKey, All: true, Overwrite: true}, false, []string{"ADDED unchanged", "DROPPED unchanged", "PRIVATE add", "REMOTE_NEW update", "SYNCED unchanged", "VAULT_NEW update"}},
		"delete":         {Request{Operation: PushDelete, Keys: []string{"DROPPED"}}, false, []string{"DROPPED delete"}},
	} {
		items, blocked := Plan(test.request, link, local, remote)
		if got := planText(items); blocked != test.blocked || !slices.Equal(got, test.want) {
			t.Errorf("%s: %v blocked=%v, want %v blocked=%v", name, got, blocked, test.want, test.blocked)
		}
	}
}
