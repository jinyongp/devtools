package valuetransfer

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/vault"
)

const host = "https://remote.example"

var (
	projects = []valuesync.Project{{ID: "1", Slug: "shop-1", Name: "Shop", Envs: []string{"dev", "prod"}}, {ID: "2", Slug: "docs-2", Name: "Docs", Envs: []string{"dev"}}}
	shop     = Place{Project: "shop-1", Env: "dev"}
	shopDev  = valuesync.Remote{Host: host, ProjectID: "1", Project: "shop-1", Name: "Shop", Env: "dev", Path: "/"}
)

// fakeProvider holds one remote. onRead stands for another command that runs
// while this one waits for the network. onWrite sees each change first: it
// returns how many of the keys arrive, and an error that ends the request.
type fakeProvider struct {
	values                    map[string]valuesync.RemoteValue
	projects                  []valuesync.Project
	signInErr, projErr, readE error
	onRead                    func()
	onWrite                   func(keys []string) (int, error)
	afterWrite                func()
	calls                     []string
	at                        valuesync.Remote
}

func newProvider(texts map[string]string) *fakeProvider {
	p := &fakeProvider{values: map[string]valuesync.RemoteValue{}, projects: projects}
	for key, value := range texts {
		p.values[key] = valuesync.RemoteValue{Text: value}
	}
	return p
}

func (p *fakeProvider) Name() string  { return "fake" }
func (p *fakeProvider) Title() string { return "Fake" }
func (p *fakeProvider) SignIn(_ context.Context, at string) (string, error) {
	p.calls = append(p.calls, "sign-in "+at)
	if at == "" {
		at = host
	}
	return at, p.signInErr
}
func (p *fakeProvider) Projects(context.Context, string) ([]valuesync.Project, error) {
	p.calls = append(p.calls, "projects")
	return p.projects, p.projErr
}
func (p *fakeProvider) Read(_ context.Context, at valuesync.Remote, _ bool) (map[string]valuesync.RemoteValue, error) {
	p.calls, p.at = append(p.calls, "read"), at
	answer := maps.Clone(p.values)
	if p.onRead != nil {
		p.onRead()
	}
	return answer, p.readE
}

func newStore(t *testing.T) values.ModernStore {
	t.Helper()
	base, err := filepath.EvalSymlinks(privateTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "data")
	id, err := vault.NewID()
	if err != nil {
		t.Fatal(err)
	}
	passphrase := vault.NewMaterial([]byte("synthetic-transfer-only"))
	defer passphrase.Destroy()
	master, err := (vault.KeyFileStore{Directory: filepath.Join(root, "vault")}).Initialize(context.Background(), id, "passphrase", vault.PassphraseProtector{VaultID: id, Passphrase: passphrase})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(master.Destroy)
	if err = (vault.FileStore{Root: root, VaultID: id, CatalogKey: master}).Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	store := values.ModernStore{Directory: filepath.Join(root, "profiles"), Profile: "app", Master: func(context.Context) (*vault.Material, error) {
		raw := master.CopyBytes()
		defer clear(raw)
		return vault.NewMaterial(raw), nil
	}}
	edit(t, store, func(e *values.Editor) (bool, *protocol.Error) { return e.CreateEnv("local") })
	return store
}

func edit(t *testing.T, store values.ModernStore, change func(*values.Editor) (bool, *protocol.Error)) {
	t.Helper()
	if _, failure := store.Update(context.Background(), change); failure != nil {
		t.Fatal(failure)
	}
}

func set(t *testing.T, store values.ModernStore, kind values.Kind, key, env, value string) {
	t.Helper()
	edit(t, store, func(e *values.Editor) (bool, *protocol.Error) { return e.Set(kind, key, env, value) })
}

func read(t *testing.T, store values.ModernStore, env string) (map[string]string, values.SyncState) {
	t.Helper()
	state, failure := store.ReadSync(context.Background(), env)
	if failure != nil {
		t.Fatal(failure)
	}
	texts := map[string]string{}
	for key, value := range state.Values {
		texts[key] = value.Text
	}
	return texts, state
}

func pull(t *testing.T, store values.ModernStore, p *fakeProvider, r PullRequest) Result {
	t.Helper()
	result, err := Pull(context.Background(), store, p, r)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func lines(items []Item) []string {
	result := []string{}
	for _, item := range items {
		line := item.Key + " " + string(item.Kind) + " " + string(item.State) + " " + string(item.Action)
		if item.Reason != "" {
			line += " " + string(item.Reason)
		}
		result = append(result, line)
	}
	return result
}

func expect(t *testing.T, name string, got []Item, want ...string) {
	t.Helper()
	if !slices.Equal(lines(got), want) {
		t.Errorf("%s:\n got %q\nwant %q", name, lines(got), want)
	}
}

func TestPullLinksAndStores(t *testing.T) {
	store := newStore(t)
	set(t, store, values.Variable, "MODE", "local", "existing")
	set(t, store, values.Secret, "PRIVATE", "", "mine")
	p := newProvider(map[string]string{"TOKEN": "one", "PUBLIC": "two", "DECLARED": "three", "MODE": "four", "my-key": "five"})
	p.values["HIDDEN"] = valuesync.RemoteValue{Hidden: true}
	p.values["BINARY"] = valuesync.RemoteValue{Text: "a\x00b"}
	request := PullRequest{Place: shop, Variables: []string{"PUBLIC"}, Declared: map[string]bool{"DECLARED": true, "ELSEWHERE": true}}
	want := []string{
		"BINARY secret remote_only skip invalid_value", "DECLARED variable remote_only add", "HIDDEN secret remote_only skip value_hidden", "MODE variable remote_only add",
		"PRIVATE secret vault_only unchanged", "PUBLIC variable remote_only add", "TOKEN secret remote_only add", "my-key secret remote_only skip invalid_name",
	}

	request.Preview = true
	result := pull(t, store, p, request)
	expect(t, "preview", result.Items, want...)
	if texts, state := read(t, store, ""); result.Changed || result.LinkCreated || !result.Applicable || len(texts) != 1 || len(state.Links) != 0 {
		t.Fatalf("a preview changed something: %+v %v", result, texts)
	}

	request.Preview = false
	result = pull(t, store, p, request)
	expect(t, "pull", result.Items, want...)
	if !result.Changed || !result.LinkCreated || !result.Applicable || result.Remote != shopDev || p.at != shopDev {
		t.Errorf("result %+v", result)
	}
	texts, state := read(t, store, "")
	if !maps.Equal(texts, map[string]string{"TOKEN": "one", "PUBLIC": "two", "DECLARED": "three", "MODE": "four", "PRIVATE": "mine"}) {
		t.Errorf("stored %v", texts)
	}
	link := state.Links.Find("fake", "")
	if link == nil || link.Remote != shopDev || link.LastSyncedAt == 0 || !slices.Equal(slices.Sorted(maps.Keys(link.Records)), []string{"DECLARED", "MODE", "PUBLIC", "TOKEN"}) {
		t.Errorf("link %+v", link)
	}
	if texts, _ = read(t, store, "local"); !maps.Equal(texts, map[string]string{"MODE": "existing"}) {
		t.Errorf("another environment changed: %v", texts)
	}

	// The link is known now, so the next pull needs no choice and no list.
	p.calls = nil
	result = pull(t, store, p, PullRequest{})
	if result.Changed || result.LinkCreated || !slices.Equal(p.calls, []string{"sign-in " + host, "read"}) {
		t.Errorf("second pull %+v, calls %q", result, p.calls)
	}
	p.values["TOKEN"] = valuesync.RemoteValue{Text: "newer"}
	set(t, store, values.Variable, "PUBLIC", "", "edited here")
	delete(p.values, "DECLARED")
	result = pull(t, store, p, PullRequest{Place: Place{Project: "1", Env: "dev", Path: "/", Host: host}})
	if texts, _ = read(t, store, ""); !result.Changed || texts["TOKEN"] != "newer" || texts["PUBLIC"] != "edited here" || texts["DECLARED"] != "three" {
		t.Errorf("third pull %+v, stored %v", result, texts)
	}
}

func TestPullStopsWithoutChanges(t *testing.T) {
	store := newStore(t)
	set(t, store, values.Secret, "BOTH", "", "mine")
	p := newProvider(map[string]string{"A": "1", "BOTH": "theirs"})
	pull(t, store, p, PullRequest{Place: shop})
	set(t, store, values.Secret, "A", "", "vault edit")
	p.values["A"] = valuesync.RemoteValue{Text: "remote edit"}
	p.values["NEW"] = valuesync.RemoteValue{Text: "n"}
	before, state := read(t, store, "")
	for name, tc := range map[string]struct {
		request PullRequest
		want    []string
	}{
		"conflict":         {PullRequest{}, []string{"A secret conflict conflict"}},
		"all":              {PullRequest{All: true}, []string{"A secret conflict conflict", "BOTH secret same_name conflict"}},
		"unknown key":      {PullRequest{Keys: []string{"NEW", "TYPO"}}, []string{"TYPO secret absent reject not_in_remote"}},
		"unknown variable": {PullRequest{Variables: []string{"NEW", "TYPO"}}, []string{"TYPO variable absent reject not_in_remote"}},
	} {
		_, err := Pull(context.Background(), store, p, tc.request)
		var blocked *BlockedError
		if !errors.As(err, &blocked) || blocked.Remote != shopDev {
			t.Fatalf("%s: %v", name, err)
		}
		expect(t, name, blocked.Items, tc.want...)
		if texts, now := read(t, store, ""); !maps.Equal(texts, before) || !now.Links.Equal(state.Links) {
			t.Errorf("%s: a stopped pull changed something: %v", name, texts)
		}
		// A preview explains conflicts, but a key that cannot be pulled is a mistake.
		tc.request.Preview = true
		result, err := Pull(context.Background(), store, p, tc.request)
		if blocked.Items[0].Action == valuesync.Stop {
			if err != nil || result.Applicable || result.Changed {
				t.Errorf("%s: preview %+v, %v", name, result, err)
			}
		} else if !errors.As(err, &blocked) {
			t.Errorf("%s: preview accepted: %+v", name, result)
		}
	}
	result := pull(t, store, p, PullRequest{All: true, Overwrite: true})
	if texts, _ := read(t, store, ""); !result.Changed || !maps.Equal(texts, map[string]string{"A": "remote edit", "BOTH": "theirs", "NEW": "n"}) {
		t.Errorf("overwrite: %+v %v", result, texts)
	}
}

func TestPullNeedsALink(t *testing.T) {
	store := newStore(t)
	for name, tc := range map[string]struct {
		place   Place
		none    bool
		reason  string
		missing []string
		choices []valuesync.Project
	}{
		"nothing chosen":  {Place{}, false, LinkMissing, []string{"project", "env"}, projects},
		"project only":    {Place{Project: "2"}, false, LinkMissing, []string{"env"}, projects[1:]},
		"env only":        {Place{Env: "dev"}, false, LinkMissing, []string{"project"}, projects},
		"unknown project": {Place{Project: "nope", Env: "dev"}, false, valuesync.NotFoundOrDenied, nil, projects},
		"unknown env":     {Place{Project: "docs-2", Env: "prod"}, false, valuesync.NotFoundOrDenied, nil, projects[1:]},
		"no projects":     {shop, true, NoProjects, nil, nil},
	} {
		p := newProvider(nil)
		if tc.none {
			p.projects = nil
		}
		_, err := Pull(context.Background(), store, p, PullRequest{Place: tc.place})
		var missing *LinkError
		if !errors.As(err, &missing) || missing.Reason != tc.reason || !slices.Equal(missing.Missing, tc.missing) || !reflect.DeepEqual(missing.Choices, tc.choices) {
			t.Errorf("%s: %+v", name, err)
		}
		if slices.Contains(p.calls, "read") {
			t.Errorf("%s: read before the link was known", name)
		}
	}
	p := newProvider(nil)
	if result := pull(t, store, p, PullRequest{Place: Place{Host: "https://self.example", Project: "1", Env: "prod", Path: "/web"}}); !result.Changed || !result.LinkCreated || len(result.Items) != 0 {
		t.Errorf("an empty remote must still be linked: %+v", result)
	}
	for _, place := range []Place{{Project: "2"}, {Env: "dev"}, {Path: "/"}, {Host: host}} {
		p.calls = nil
		_, err := Pull(context.Background(), store, p, PullRequest{Place: place})
		var conflict *LinkError
		if !errors.As(err, &conflict) || conflict.Reason != LinkConflict || conflict.Remote.Path != "/web" || p.calls != nil {
			t.Errorf("%+v: %v, calls %q", place, err, p.calls)
		}
	}
}

func TestPullChecksTheVaultBeforeTheNetwork(t *testing.T) {
	store := newStore(t)
	p := newProvider(nil)
	var failure *protocol.Error
	if _, err := Pull(context.Background(), store, p, PullRequest{Env: "missing", Place: shop}); !errors.As(err, &failure) || failure.Code != "env_not_found" {
		t.Errorf("missing environment: %v", err)
	}
	store.Master = func(context.Context) (*vault.Material, error) { return nil, vault.ErrLocked }
	if _, err := Pull(context.Background(), store, p, PullRequest{Place: shop}); !errors.As(err, &failure) || failure.Code != "vault_locked" {
		t.Errorf("locked vault: %v", err)
	}
	if p.calls != nil {
		t.Errorf("the provider was asked: %q", p.calls)
	}
}

func TestPullKeepsValuesWhenTheProviderFails(t *testing.T) {
	store := newStore(t)
	p := newProvider(map[string]string{"A": "1"})
	offline := &valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.Offline}
	for name, fail := range map[string]*error{"sign-in": &p.signInErr, "projects": &p.projErr, "read": &p.readE} {
		*fail = offline
		if _, err := Pull(context.Background(), store, p, PullRequest{Place: shop}); !errors.Is(err, offline) {
			t.Errorf("%s: %v", name, err)
		}
		*fail = nil
	}
	pull(t, store, p, PullRequest{Place: shop})
	p.values = nil
	for name, fail := range map[string]*error{"sign-in": &p.signInErr, "read": &p.readE} {
		*fail = offline
		var located *RemoteError
		if _, err := Pull(context.Background(), store, p, PullRequest{}); !errors.As(err, &located) || located.Remote != shopDev || !errors.Is(err, offline) {
			t.Errorf("linked %s: %v", name, err)
		}
		*fail = nil
	}
	if texts, state := read(t, store, ""); !maps.Equal(texts, map[string]string{"A": "1"}) || len(state.Links[0].Records) != 1 {
		t.Errorf("a failed pull changed something: %v", texts)
	}
}

// Another command may finish while this one waits for the network.
func TestPullDecidesAgainAfterAConcurrentChange(t *testing.T) {
	unlink := func(t *testing.T, store values.ModernStore, replacement ...valuesync.Link) {
		if _, failure := store.UpdateSync(context.Background(), "", func(state *values.SyncState, _ *values.Editor) *protocol.Error {
			state.Links = replacement
			return nil
		}); failure != nil {
			t.Fatal(failure)
		}
	}
	elsewhere := valuesync.Link{Provider: "fake", Remote: valuesync.Remote{Host: host, ProjectID: "2", Project: "docs-2", Name: "Docs", Env: "dev", Path: "/"}}
	for name, tc := range map[string]struct {
		linked  bool
		during  func(*testing.T, values.ModernStore)
		reason  string // of a LinkError
		blocked bool
	}{
		"vault edit":          {true, func(t *testing.T, s values.ModernStore) { set(t, s, values.Secret, "A", "", "vault edit") }, "", true},
		"other key":           {true, func(t *testing.T, s values.ModernStore) { set(t, s, values.Secret, "OTHER", "", "x") }, "", false},
		"unlinked":            {true, func(t *testing.T, s values.ModernStore) { unlink(t, s) }, LinkMissing, false},
		"linked elsewhere":    {true, func(t *testing.T, s values.ModernStore) { unlink(t, s, elsewhere) }, LinkConflict, false},
		"first link":          {false, func(t *testing.T, s values.ModernStore) { unlink(t, s, elsewhere) }, LinkConflict, false},
		"same key first link": {false, func(t *testing.T, s values.ModernStore) { set(t, s, values.Secret, "A", "", "mine") }, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := newStore(t)
			p := newProvider(map[string]string{"A": "old"})
			request := PullRequest{Place: shop}
			if tc.linked {
				pull(t, store, p, request)
			}
			p.values["A"] = valuesync.RemoteValue{Text: "new"}
			var expected map[string]string
			p.onRead = func() {
				tc.during(t, store)
				expected, _ = read(t, store, "")
			}
			result, err := Pull(context.Background(), store, p, request)
			var link *LinkError
			var blocked *BlockedError
			switch {
			case tc.reason != "":
				if !errors.As(err, &link) || link.Reason != tc.reason {
					t.Fatalf("got %+v, %v", result, err)
				}
			case tc.blocked:
				if !errors.As(err, &blocked) {
					t.Fatalf("got %+v, %v", result, err)
				}
			case err != nil:
				t.Fatal(err)
			case name == "other key":
				expected["A"] = "new"
			}
			if texts, _ := read(t, store, ""); !maps.Equal(texts, expected) {
				t.Errorf("stored %v, want %v", texts, expected)
			}
		})
	}
}

// A second transfer waits, because its reading could be older than the records
// of the first.
func TestTransfersRunOneAtATime(t *testing.T) {
	store := newStore(t)
	first, second := newProvider(map[string]string{"A": "old"}), newProvider(map[string]string{"A": "newest"})
	other := make(chan Result)
	first.onRead = func() {
		go func() { other <- pull(t, store, second, PullRequest{Place: shop}) }()
		select {
		case <-other:
			t.Error("the second transfer did not wait")
		case <-time.After(300 * time.Millisecond):
		}
		// A preview changes nothing, so it does not wait.
		if preview := pull(t, store, newProvider(nil), PullRequest{Place: shop, Preview: true}); preview.Changed {
			t.Errorf("preview %+v", preview)
		}
	}
	if result := pull(t, store, first, PullRequest{Place: shop}); !result.LinkCreated {
		t.Errorf("first %+v", result)
	}
	if result := <-other; result.LinkCreated || !result.Changed {
		t.Errorf("second %+v", result)
	}
	if texts, state := read(t, store, ""); texts["A"] != "newest" || len(state.Links) != 1 {
		t.Errorf("stored %v, links %+v", texts, state.Links)
	}

	release, failure := store.LockSync(context.Background())
	if failure != nil {
		t.Fatal(failure)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := Pull(ctx, store, first, PullRequest{}); !errors.As(err, &failure) || failure.Code != "deadline_exceeded" {
		t.Errorf("waiting could not be canceled: %v", err)
	}
}

// failingStore cannot save what was decided, as with a full disk.
type failingStore struct{ values.ModernStore }

var errFull = protocol.NewError("storage_error", "Cannot save.", 3, nil)

func (s failingStore) UpdateSync(ctx context.Context, env string, change func(*values.SyncState, *values.Editor) *protocol.Error) (bool, *protocol.Error) {
	return s.ModernStore.UpdateSync(ctx, env, func(state *values.SyncState, editor *values.Editor) *protocol.Error {
		if failure := change(state, editor); failure != nil {
			return failure
		}
		return errFull
	})
}

// watchedStore keeps the errors that ended an update.
type watchedStore struct {
	values.ModernStore
	ended *[]*protocol.Error
}

func (s watchedStore) UpdateSync(ctx context.Context, env string, change func(*values.SyncState, *values.Editor) *protocol.Error) (bool, *protocol.Error) {
	changed, failure := s.ModernStore.UpdateSync(ctx, env, change)
	*s.ended = append(*s.ended, failure)
	return changed, failure
}

// The store writes the profile and environment into an error it returns, so two
// transfers that stop at the same time must not share one.
func TestStoppedTransfersDoNotShareAnError(t *testing.T) {
	store := newStore(t)
	set(t, store, values.Secret, "A", "", "mine")
	p := newProvider(map[string]string{"A": "theirs"})
	pull(t, store, p, PullRequest{Place: shop})
	ended := []*protocol.Error{}
	watched := watchedStore{store, &ended}
	for range 2 {
		var blocked *BlockedError
		if _, err := Pull(context.Background(), watched, p, PullRequest{All: true}); !errors.As(err, &blocked) {
			t.Fatalf("the pull was not stopped: %v", err)
		}
		if _, err := Unlink(context.Background(), watched, p.Name(), "", []string{"TYPO"}); !errors.As(err, &blocked) {
			t.Fatalf("the unlink was not stopped: %v", err)
		}
	}
	seen := map[*protocol.Error]bool{}
	for _, failure := range ended {
		if failure == nil || seen[failure] {
			t.Fatalf("%d updates ended with a shared or missing error", len(ended))
		}
		seen[failure] = true
	}
	if len(seen) != 4 {
		t.Fatalf("%d updates", len(seen))
	}
}

func TestPullKeepsEverythingWhenSavingFails(t *testing.T) {
	store := newStore(t)
	set(t, store, values.Secret, "A", "", "before")
	p := newProvider(map[string]string{"A": "after", "B": "new"})
	request := PullRequest{Place: shop, All: true, Overwrite: true}
	if result, err := Pull(context.Background(), failingStore{store}, p, request); !errors.Is(err, errFull) || result.Items != nil {
		t.Errorf("got %+v, %v", result, err)
	}
	if texts, state := read(t, store, ""); !maps.Equal(texts, map[string]string{"A": "before"}) || len(state.Links) != 0 {
		t.Errorf("a failed save changed something: %v %+v", texts, state.Links)
	}
	// Nothing is left behind that stops the same command from working later.
	if result := pull(t, store, p, request); !result.Changed || !result.LinkCreated {
		t.Errorf("retry %+v", result)
	}
}
