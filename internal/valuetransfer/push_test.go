package valuetransfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/valuesync"
)

func (p *fakeProvider) Unsupported(value string) valuesync.Reason {
	if value == "" {
		return valuesync.EmptyValue
	}
	return ""
}
func (p *fakeProvider) NewProject(name string) []string { return []string{"fake", name} }
func (p *fakeProvider) CreateProject(context.Context, string, string) (valuesync.Project, error) {
	return valuesync.Project{}, nil
}
func (p *fakeProvider) Login(context.Context, string, io.Reader, io.Writer) error { return nil }

// change applies one request the way the infisical command does: it checks
// every key first and then changes one after another. A deletion does not
// check first.
func (p *fakeProvider) change(action string, keys []string, exists bool, apply func(key string)) error {
	slices.Sort(keys)
	p.calls = append(p.calls, action+" "+strings.Join(keys, ","))
	count, failure := len(keys), error(nil)
	if p.onWrite != nil {
		count, failure = p.onWrite(keys)
	}
	for i, key := range keys {
		if _, found := p.values[key]; found != exists {
			if action != "delete" {
				return valuesync.ErrMoved
			}
			count, failure = min(count, i), valuesync.ErrMoved
			break
		}
	}
	for _, key := range keys[:count] {
		apply(key)
	}
	if p.afterWrite != nil {
		p.afterWrite()
	}
	return failure
}
func (p *fakeProvider) Create(_ context.Context, _ valuesync.Remote, texts map[string]string) error {
	return p.change("create", slices.Collect(maps.Keys(texts)), false, func(key string) { p.values[key] = valuesync.RemoteValue{Text: texts[key]} })
}
func (p *fakeProvider) Update(_ context.Context, _ valuesync.Remote, texts map[string]string) error {
	return p.change("update", slices.Collect(maps.Keys(texts)), true, func(key string) { p.values[key] = valuesync.RemoteValue{Text: texts[key]} })
}
func (p *fakeProvider) Delete(_ context.Context, _ valuesync.Remote, keys []string) error {
	return p.change("delete", slices.Clone(keys), true, func(key string) { delete(p.values, key) })
}

func (p *fakeProvider) texts() map[string]string {
	result := map[string]string{}
	for key, value := range p.values {
		result[key] = value.Text
	}
	return result
}

func push(t *testing.T, store values.ModernStore, p *fakeProvider, r PushRequest) Result {
	t.Helper()
	result, err := Push(context.Background(), store, p, r)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func unset(t *testing.T, store values.ModernStore, key string) {
	t.Helper()
	edit(t, store, func(e *values.Editor) (bool, *protocol.Error) { return e.Unset(values.Secret, key, "") })
}

func TestPushSharesOnlyWhatWasChosen(t *testing.T) {
	store := newStore(t)
	set(t, store, values.Secret, "TOKEN", "", "one")
	set(t, store, values.Variable, "MODE", "", "two")
	set(t, store, values.Secret, "MINE", "", "three")
	set(t, store, values.Secret, "LOCAL", "local", "four")
	p := newProvider(map[string]string{"MINE": "theirs", "OTHER": "five"})

	result := push(t, store, p, PushRequest{Place: shop})
	expect(t, "first push", result.Items, "MINE secret same_name unchanged", "MODE variable vault_only unchanged", "OTHER secret remote_only unchanged", "TOKEN secret vault_only unchanged")
	if !result.Changed || !result.LinkCreated || result.Remote != shopDev || !maps.Equal(p.texts(), map[string]string{"MINE": "theirs", "OTHER": "five"}) {
		t.Errorf("the first push must only link: %+v %v", result, p.texts())
	}

	result = push(t, store, p, PushRequest{Keys: []string{"TOKEN", "MODE"}, Preview: true})
	expect(t, "preview", result.Items, "MODE variable vault_only add", "TOKEN secret vault_only add")
	if other := push(t, store, p, PushRequest{Env: "local", Place: shop, Preview: true}); other.LinkCreated {
		t.Error("a preview claims to have linked the environment")
	}
	if result.Changed || len(p.texts()) != 2 {
		t.Errorf("a preview changed something: %+v", result)
	}
	p.calls = nil
	result = push(t, store, p, PushRequest{Keys: []string{"TOKEN", "MODE"}})
	if !result.Changed || result.LinkCreated || !slices.Equal(p.calls, []string{"sign-in " + host, "read", "create MODE,TOKEN", "read"}) {
		t.Errorf("push %+v, calls %q", result, p.calls)
	}
	if want := map[string]string{"MINE": "theirs", "OTHER": "five", "TOKEN": "one", "MODE": "two"}; !maps.Equal(p.texts(), want) {
		t.Errorf("remote %v", p.texts())
	}

	// A later push without options sends only shared keys that changed.
	set(t, store, values.Secret, "TOKEN", "", "newer")
	set(t, store, values.Secret, "MINE", "", "changed too")
	result = push(t, store, p, PushRequest{})
	expect(t, "changed", result.Items, "MINE secret same_name unchanged", "MODE variable in_sync unchanged", "OTHER secret remote_only unchanged", "TOKEN secret vault_changed update")
	if p.values["TOKEN"].Text != "newer" || p.values["MINE"].Text != "theirs" {
		t.Errorf("remote %v", p.texts())
	}
	p.calls = nil
	if result = push(t, store, p, PushRequest{}); result.Changed || !slices.Equal(p.calls, []string{"sign-in " + host, "read"}) {
		t.Errorf("nothing to do: %+v, calls %q", result, p.calls)
	}
	if result = pull(t, store, p, PullRequest{Keys: []string{"TOKEN"}}); result.Changed {
		t.Errorf("a pull right after a push: %+v", result)
	}
}

func TestPushDeletes(t *testing.T) {
	store := newStore(t)
	for _, key := range []string{"A", "B", "KEPT"} {
		set(t, store, values.Secret, key, "", "1")
	}
	p := newProvider(map[string]string{"THEIRS": "x"})
	push(t, store, p, PushRequest{Place: shop, All: true})
	unset(t, store, "A")
	unset(t, store, "B")
	expect(t, "plain push", push(t, store, p, PushRequest{}).Items, "A secret vault_deleted unchanged", "B secret vault_deleted unchanged", "KEPT secret in_sync unchanged", "THEIRS secret remote_only unchanged")

	p.values["B"] = valuesync.RemoteValue{Text: "changed there"}
	for key, want := range map[string]string{"B": "B secret vault_deleted conflict", "KEPT": "KEPT secret in_sync reject key_still_in_vault", "THEIRS": "THEIRS secret remote_only reject not_shared", "NONE": "NONE secret absent reject not_in_remote"} {
		var blocked *BlockedError
		if _, err := Push(context.Background(), store, p, PushRequest{Delete: []string{"A", key}}); !errors.As(err, &blocked) || !slices.Equal(lines(blocked.Items), []string{want}) {
			t.Errorf("%s: %v", key, err)
		}
	}
	if len(p.values) != 4 {
		t.Fatalf("a stopped deletion deleted something: %v", p.texts())
	}
	p.calls = nil
	result := push(t, store, p, PushRequest{Delete: []string{"A", "B"}, Overwrite: true})
	if !slices.Equal(p.calls, []string{"sign-in " + host, "read", "delete A,B"}) {
		t.Errorf("calls %q", p.calls)
	}
	expect(t, "deleted", result.Items, "A secret vault_deleted delete", "B secret vault_deleted delete")
	if _, state := read(t, store, ""); len(p.values) != 2 || len(state.Links[0].Records) != 1 {
		t.Errorf("remote %v, records %v", p.texts(), state.Links[0].Records)
	}
}

func TestPushReportsWhatWasDeleted(t *testing.T) {
	lost := &valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.Timeout}
	keys := []string{"A", "B", "C"}
	for name, tc := range map[string]struct {
		moved   string // deleted by someone else right before the request
		arrives int
		err     error
		done    []string
	}{
		"moved in between": {"B", 3, valuesync.ErrMoved, []string{"A", "B"}},
		"moved at the end": {"C", 3, nil, keys},
		"lost halfway":     {"", 2, lost, []string{"A", "B"}},
		"lost answer":      {"", 3, lost, keys},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, p := newStore(t), newProvider(nil)
			for _, key := range keys {
				set(t, store, values.Secret, key, "", "1")
			}
			push(t, store, p, PushRequest{Place: shop, All: true})
			for _, key := range keys {
				unset(t, store, key)
			}
			p.onWrite = func([]string) (int, error) {
				delete(p.values, tc.moved)
				return tc.arrives, tc.err
			}
			_, err := Push(context.Background(), store, p, PushRequest{Delete: keys})
			pending := keys[len(tc.done):]
			var stopped *PushError
			if len(pending) == 0 {
				if err != nil {
					t.Errorf("everything was deleted: %v", err)
				}
			} else if !errors.As(err, &stopped) || !errors.Is(err, tc.err) || !stopped.Deletes || !slices.Equal(stopped.Done, tc.done) || !slices.Equal(stopped.Pending, pending) || stopped.Unknown != nil {
				t.Fatalf("got %+v, %v", stopped, err)
			}
			if _, state := read(t, store, ""); len(state.Links[0].Records) != len(pending) {
				t.Errorf("records %v", state.Links[0].Records)
			}
			p.onWrite = nil
			if len(pending) > 0 {
				push(t, store, p, PushRequest{Delete: pending})
			}
			if len(p.values) != 0 {
				t.Errorf("remote %v", p.texts())
			}
		})
	}
}

func TestPushRefusesWhatTheProviderWouldChange(t *testing.T) {
	store := newStore(t)
	for key, value := range map[string]string{"GOOD": "1", "EMPTY": "", "REF": "mine", "SAME_REF": "result", "IMPORT": "mine", "HIDDEN": "mine"} {
		set(t, store, values.Secret, key, "", value)
	}
	p := newProvider(nil)
	p.values["REF"] = valuesync.RemoteValue{Text: "result", Reference: true}
	p.values["SAME_REF"] = valuesync.RemoteValue{Text: "result", Reference: true}
	p.values["IMPORT"] = valuesync.RemoteValue{Text: "theirs", Imported: true}
	p.values["HIDDEN"] = valuesync.RemoteValue{Hidden: true}
	refused := func(name string, r PushRequest, want ...string) {
		t.Helper()
		before := p.texts()
		var unsupported *UnsupportedError
		if _, err := Push(context.Background(), store, p, r); !errors.As(err, &unsupported) || !slices.Equal(lines(unsupported.Items), want) {
			t.Errorf("%s: %v", name, err)
		}
		if !maps.Equal(before, p.texts()) {
			t.Errorf("%s: changed %v", name, p.texts())
		}
	}
	keys := PushRequest{Place: shop, Keys: []string{"GOOD", "EMPTY", "REF", "IMPORT"}, Overwrite: true}
	want := []string{"EMPTY secret vault_only add empty_value", "IMPORT secret same_name update imported", "REF secret same_name update remote_reference"}
	refused("named", keys, want...)
	keys.Preview = true
	refused("named preview", keys, want...)

	result := push(t, store, p, PushRequest{Place: shop, All: true, Overwrite: true})
	expect(t, "all", result.Items, "EMPTY secret vault_only skip empty_value", "GOOD secret vault_only add", "HIDDEN secret same_name skip value_hidden", "IMPORT secret same_name skip imported", "REF secret same_name skip remote_reference", "SAME_REF secret same_name share")
	if p.values["REF"].Text != "result" || p.values["GOOD"].Text != "1" {
		t.Errorf("remote %v", p.texts())
	}
	past := time.Now().Add(-time.Hour).Unix()
	expired := values.SyncState{Values: map[string]values.SyncValue{"OLD": {Kind: values.Secret, Text: "1", ExpiresAt: &past}}}
	var unsupported *UnsupportedError
	if _, err := (PushRequest{Keys: []string{"OLD"}}).plan(valuesync.Link{}, expired, nil, p.Unsupported); !errors.As(err, &unsupported) || !slices.Equal(lines(unsupported.Items), []string{"OLD secret vault_only add expired"}) {
		t.Errorf("expired: %v", err)
	}
	// A shared key that can no longer be pushed must not be forgotten silently.
	set(t, store, values.Secret, "GOOD", "", "")
	refused("shared", PushRequest{}, "GOOD secret vault_changed update empty_value")
	refused("shared with all", PushRequest{All: true}, "GOOD secret vault_changed update empty_value")
}

func TestPushReportsWhatArrived(t *testing.T) {
	limited := &valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.RateLimited}
	all := func(prefix string, from, to int) (keys []string) {
		for i := from; i < to; i++ {
			keys = append(keys, fmt.Sprintf("%s%02d", prefix, i))
		}
		return keys
	}
	setup := func(t *testing.T) (values.ModernStore, *fakeProvider) {
		store, p := newStore(t), newProvider(nil)
		edit(t, store, func(e *values.Editor) (bool, *protocol.Error) {
			for _, key := range all("K", 0, 50) {
				if _, failure := e.Set(values.Secret, key, "", "value"); failure != nil {
					return false, failure
				}
			}
			return true, nil
		})
		return store, p
	}
	request := PushRequest{Place: shop, All: true}
	for name, tc := range map[string]struct {
		// The second of three requests changes this many keys and fails.
		arrives int
		err     error
		then    func(p *fakeProvider, cancel context.CancelFunc)
		done    int
		unknown []string
	}{
		"stopped halfway":        {5, limited, nil, 25, nil},
		"lost answer":            {20, &valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.Timeout}, nil, 40, nil},
		"cannot check":           {5, limited, func(p *fakeProvider, _ context.CancelFunc) { p.readE = limited }, 20, all("K", 20, 40)},
		"canceled while sending": {5, context.Canceled, func(_ *fakeProvider, cancel context.CancelFunc) { cancel() }, 20, all("K", 20, 40)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, p := setup(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			requests := 0
			p.onWrite = func(keys []string) (int, error) {
				if requests++; requests < 2 {
					return len(keys), nil
				}
				if tc.then != nil {
					tc.then(p, cancel)
				}
				return tc.arrives, tc.err
			}
			_, err := Push(ctx, store, p, request)
			var stopped *PushError
			if !errors.As(err, &stopped) || !errors.Is(err, tc.err) {
				t.Fatalf("got %v", err)
			}
			if !slices.Equal(stopped.Done, all("K", 0, tc.done)) || !slices.Equal(stopped.Unknown, tc.unknown) || len(stopped.Done)+len(stopped.Unknown)+len(stopped.Pending) != 50 {
				t.Errorf("done %q\nunknown %q\npending %q", stopped.Done, stopped.Unknown, stopped.Pending)
			}
			// The link and the confirmed keys are remembered, so the same
			// command without the place finishes the rest.
			if _, state := read(t, store, ""); len(state.Links) != 1 || len(state.Links[0].Records) != tc.done {
				t.Errorf("links %+v", state.Links)
			}
			p.onWrite, p.readE = nil, nil
			if result := push(t, store, p, PushRequest{All: true}); !result.Changed || len(p.values) != 50 {
				t.Errorf("repeated push left %d keys", len(p.values))
			}
			if _, state := read(t, store, ""); len(state.Links[0].Records) != 50 {
				t.Errorf("%d records", len(state.Links[0].Records))
			}
		})
	}

	t.Run("nothing arrived", func(t *testing.T) {
		store, p := setup(t)
		p.onWrite = func([]string) (int, error) { return 0, limited }
		var located *RemoteError
		if _, err := Push(context.Background(), store, p, request); !errors.As(err, &located) || !errors.Is(err, limited) {
			t.Errorf("got %v", err)
		}
		if _, state := read(t, store, ""); len(state.Links) != 0 {
			t.Errorf("linked without a transfer: %+v", state.Links)
		}
	})
	t.Run("changed right after", func(t *testing.T) {
		store, p := setup(t)
		p.afterWrite = func() { p.values["K00"] = valuesync.RemoteValue{Text: "someone else"} }
		var stopped *PushError
		if _, err := Push(context.Background(), store, p, request); !errors.As(err, &stopped) || !slices.Equal(stopped.Unknown, all("K", 0, 1)) || len(stopped.Done) != 49 || stopped.Pending != nil {
			t.Errorf("got %+v, %v", stopped, err)
		}
		p.afterWrite = nil
		if result := push(t, store, p, PushRequest{}); result.Changed || p.values["K00"].Text != "someone else" {
			t.Errorf("replaced the later remote value: %+v", result)
		}
	})
	t.Run("keys keep moving", func(t *testing.T) {
		store, p := setup(t)
		p.onWrite = func(keys []string) (int, error) {
			p.values[keys[0]] = valuesync.RemoteValue{Text: "value"}
			return 0, nil
		}
		var stopped *PushError
		if _, err := Push(context.Background(), store, p, request); !errors.As(err, &stopped) || !errors.Is(err, valuesync.ErrMoved) || stopped.Done != nil {
			t.Errorf("got %v", err)
		}
	})
}

// Someone else adds or removes a key between reading and writing.
func TestPushDecidesAgainWhenKeysMoved(t *testing.T) {
	store := newStore(t)
	set(t, store, values.Secret, "A", "", "mine")
	set(t, store, values.Secret, "B", "", "same")
	p := newProvider(nil)
	p.onWrite = func(keys []string) (int, error) {
		p.onWrite = nil
		p.values["B"] = valuesync.RemoteValue{Text: "same"}
		return len(keys), nil
	}
	result := push(t, store, p, PushRequest{Place: shop, All: true})
	expect(t, "added meanwhile", result.Items, "A secret vault_only add", "B secret same_name share")

	set(t, store, values.Secret, "A", "", "newer")
	p.onWrite = func(keys []string) (int, error) {
		p.onWrite = nil
		delete(p.values, "A")
		return len(keys), nil
	}
	result = push(t, store, p, PushRequest{})
	expect(t, "removed meanwhile", result.Items, "A secret remote_deleted unchanged", "B secret in_sync unchanged")

	set(t, store, values.Secret, "C", "", "mine")
	p.onWrite = func(keys []string) (int, error) {
		p.onWrite = nil
		p.values["C"] = valuesync.RemoteValue{Text: "theirs"}
		return len(keys), nil
	}
	var blocked *BlockedError
	if _, err := Push(context.Background(), store, p, PushRequest{Keys: []string{"C"}}); !errors.As(err, &blocked) || p.values["C"].Text != "theirs" {
		t.Errorf("got %v, remote %v", err, p.texts())
	}
}

func TestPushSurvivesAFailedRecord(t *testing.T) {
	store := newStore(t)
	set(t, store, values.Secret, "A", "", "1")
	p := newProvider(nil)
	var unrecorded *UnrecordedError
	if _, err := Push(context.Background(), failingStore{store}, p, PushRequest{Place: shop, All: true}); !errors.As(err, &unrecorded) || !errors.Is(err, errFull) || p.values["A"].Text != "1" {
		t.Errorf("got %v", err)
	}
	expect(t, "repeated", push(t, store, p, PushRequest{Place: shop, All: true}).Items, "A secret same_name share")
}

// Two computers and people editing the remote directly, in random order. No
// command may replace a value that changed since that computer last synced it,
// or touch a key that it does not share.
func TestRandomTransfersBetweenTwoComputers(t *testing.T) {
	for seed := range uint64(4) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			random := rand.New(rand.NewPCG(seed, 1))
			p := newProvider(nil)
			computers := []values.ModernStore{newStore(t), newStore(t)}
			for _, s := range computers {
				pull(t, s, p, PullRequest{Place: shop})
			}
			keys := []string{"A", "B", "C"}
			pick := func() string { return keys[random.IntN(len(keys))] }
			text := func() string { return fmt.Sprintf("v%d", random.IntN(4)) }
			done := map[string]int{}
			for step := range 80 {
				s := computers[random.IntN(2)]
				switch random.IntN(8) {
				case 0, 1:
					set(t, s, values.Secret, pick(), "", text())
					continue
				case 2:
					if key := pick(); has(t, s, key) {
						unset(t, s, key)
					}
					continue
				case 3:
					if random.IntN(3) == 0 {
						delete(p.values, pick())
					} else {
						p.values[pick()] = valuesync.RemoteValue{Text: text()}
					}
					continue
				}
				operation, key, all, overwrite := random.IntN(5), pick(), random.IntN(3) == 0, random.IntN(4) == 0
				name := fmt.Sprintf("step %d: operation %d %s all=%t overwrite=%t", step, operation, key, all, overwrite)
				before, state := read(t, s, "")
				remoteBefore, records := p.texts(), state.Links[0].Records
				// Sometimes only a part of the keys arrives, or no answer does.
				interrupted := random.IntN(5) == 0
				if interrupted {
					p.onWrite = func(keys []string) (int, error) {
						if random.IntN(2) == 0 {
							return random.IntN(len(keys) + 1), limitedFor(time.Microsecond)
						}
						return random.IntN(len(keys) + 1), &valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.Timeout}
					}
				}
				named := operation >= 2
				all = all && named && operation != 4
				chosen := []string{key}
				if all {
					chosen = nil
				}
				var err error
				switch operation {
				case 0:
					_, err = Pull(context.Background(), s, p, PullRequest{})
				case 1:
					_, err = Push(context.Background(), s, p, PushRequest{})
				case 2:
					_, err = Pull(context.Background(), s, p, PullRequest{Keys: chosen, All: all, Overwrite: overwrite})
				case 3:
					_, err = Push(context.Background(), s, p, PushRequest{Keys: chosen, All: all, Overwrite: overwrite})
				case 4:
					_, err = Push(context.Background(), s, p, PushRequest{Delete: chosen, Overwrite: overwrite})
				}
				p.onWrite = nil
				var blocked *BlockedError
				after, state := read(t, s, "")
				switch {
				case errors.As(err, &blocked):
					if !maps.Equal(before, after) || !maps.Equal(remoteBefore, p.texts()) || !maps.Equal(records, state.Links[0].Records) {
						t.Fatalf("%s: a stopped command changed something", name)
					}
				case err != nil && !interrupted:
					t.Fatalf("%s: %v", name, err)
				}
				done[fmt.Sprint(operation, blocked != nil)]++
				for _, key := range keys {
					record, shared := records[key]
					replaced := func(side, old string, had bool, now string) {
						if had && now != old && (!shared && !named || !overwrite && (!shared || valuesync.FingerprintOf(old) != record)) {
							t.Fatalf("%s: replaced the changed %s value of %s", name, side, key)
						}
					}
					old, had := before[key]
					replaced("vault", old, had, after[key])
					old, had = remoteBefore[key]
					replaced("remote", old, had, p.values[key].Text)
					if named && !all && !slices.Contains(chosen, key) && (after[key] != before[key] || p.values[key].Text != remoteBefore[key]) {
						t.Fatalf("%s: changed %s, which was not named", name, key)
					}
				}
			}
			// Choosing one side for every key must bring both computers together.
			push(t, computers[0], p, PushRequest{All: true, Overwrite: true})
			for _, s := range computers {
				pull(t, s, p, PullRequest{All: true, Overwrite: true})
				texts, state := read(t, s, "")
				for key, value := range p.texts() {
					if texts[key] != value || state.Links[0].Records[key] != valuesync.FingerprintOf(value) {
						t.Errorf("%s did not end up in sync", key)
					}
				}
			}
			if len(done) < 5 {
				t.Errorf("too few kinds of commands ran: %v", done)
			}
		})
	}
}

func has(t *testing.T, store values.ModernStore, key string) bool {
	t.Helper()
	texts, _ := read(t, store, "")
	_, exists := texts[key]
	return exists
}
