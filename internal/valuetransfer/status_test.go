package valuetransfer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
)

func TestStatusAndUnlink(t *testing.T) {
	store, p := newStore(t), newProvider(map[string]string{"OLD": "1"})
	set(t, store, values.Secret, "A", "", "1")
	set(t, store, values.Variable, "B", "", "1")
	push(t, store, p, PushRequest{Place: shop, All: true})
	pull(t, store, p, PullRequest{Keys: []string{"OLD"}})
	push(t, store, p, PushRequest{Env: "local", Place: shop})
	set(t, store, values.Secret, "A", "", "2")
	set(t, store, values.Secret, "NEW", "", "1")
	unset(t, store, "OLD")
	p.calls = nil
	status := func(s Store) (result []string, locked *protocol.Error) {
		t.Helper()
		outline, failure := store.OutlineSync(context.Background(), "")
		if failure != nil {
			t.Fatal(failure)
		}
		links, locked, failure := Status(context.Background(), s, outline.Links, outline.Kinds)
		if failure != nil {
			t.Fatal(failure)
		}
		for _, link := range links {
			for _, key := range link.Keys {
				result = append(result, fmt.Sprintf("%s%s %s %s", link.Env, key.Key, key.Kind, key.State))
			}
		}
		return result, locked
	}
	want := []string{"A secret vault_changed", "B variable unchanged", "NEW secret vault_only", "OLD secret vault_deleted"}
	if got, locked := status(store); locked != nil || !slices.Equal(got, want) {
		t.Errorf("status %q, locked %v", got, locked)
	}
	shut := protocol.NewError("vault_locked", "locked", 3, nil)
	if got, locked := status(lockedStore{store, shut}); locked != shut || !slices.Equal(got, []string{"A secret unknown", "B variable unknown", "OLD secret unknown"}) {
		t.Errorf("locked status %q, %v", got, locked)
	}

	ctx := context.Background()
	before, failure := store.OutlineSync(ctx, "")
	if failure != nil {
		t.Fatal(failure)
	}
	broken := protocol.NewError("storage_error", "broken", 1, nil)
	if got, locked, failure := Status(ctx, lockedStore{store, broken}, before.Links, before.Kinds); got != nil || locked != nil || failure != broken {
		t.Errorf("unreadable values: %+v, %v, %v", got, locked, failure)
	}
	var blocked *BlockedError
	if _, err := Unlink(ctx, store, "fake", "", []string{"B", "NEW"}); !errors.As(err, &blocked) || !slices.Equal(lines(blocked.Items), []string{"NEW secret vault_only reject not_shared"}) || blocked.Remote != shopDev {
		t.Errorf("a private key: %v", err)
	}
	if got, _ := status(store); !slices.Equal(got, want) {
		t.Errorf("a refused unlink changed %q", got)
	}
	result, err := Unlink(ctx, store, "fake", "", []string{"B"})
	if err != nil || result.Whole || *result.Remote != shopDev || len(result.Items) != 1 {
		t.Errorf("unlink a key: %+v, %v", result, err)
	}
	if result, err = Unlink(ctx, store, "fake", "", nil); err != nil || !result.Whole || len(result.Items) != 2 {
		t.Errorf("unlink: %+v, %v", result, err)
	}
	texts, state := read(t, store, "")
	if len(state.Links) != 1 || state.Links[0].Env != "local" || !maps.Equal(texts, map[string]string{"A": "2", "B": "1", "NEW": "1"}) {
		t.Errorf("links %+v, values %v", state.Links, texts)
	}
	if got, _, failure := Status(ctx, store, before.Links, before.Kinds); failure != nil || len(got) != 1 || got[0].Env != "local" {
		t.Errorf("a link that is gone: %+v, %v", got, failure)
	}
	if result, err = Unlink(ctx, store, "fake", "", nil); err != nil || result.Remote != nil {
		t.Errorf("unlink twice: %+v, %v", result, err)
	}
	fresh := store
	fresh.Profile = "fresh"
	if result, err = Unlink(ctx, fresh, "fake", "", nil); err != nil || result.Remote != nil {
		t.Errorf("unlink a new profile: %+v, %v", result, err)
	}
	if outline, failure := fresh.OutlineSync(ctx, ""); failure != nil || outline.Kinds != nil {
		t.Error("unlink created a profile")
	}
	if len(p.calls) != 0 {
		t.Errorf("the provider was asked: %q", p.calls)
	}
}

// lockedStore cannot open the values.
type lockedStore struct {
	values.ModernStore
	failure *protocol.Error
}

func (s lockedStore) ReadSync(context.Context, string) (values.SyncState, *protocol.Error) {
	return values.SyncState{}, s.failure
}
