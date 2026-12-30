package values

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/vault"
)

func syncStore(t *testing.T) (ModernStore, vault.FileStore, *vault.Material) {
	t.Helper()
	root, files, master, _ := vaultSnapshotFixture(t, 0)
	return ModernStore{Directory: filepath.Join(root, "profiles"), Profile: "app", Master: snapshotMaster(master, new(atomic.Int32))}, files, master
}

func readSync(t *testing.T, s ModernStore, env string) SyncState {
	t.Helper()
	state, failure := s.ReadSync(context.Background(), env)
	if failure != nil {
		t.Fatalf("read %s: %v", env, failure)
	}
	return state
}

func updateSync(t *testing.T, s ModernStore, env string, change func(*SyncState, *Editor) *protocol.Error) bool {
	t.Helper()
	changed, failure := s.UpdateSync(context.Background(), env, change)
	if failure != nil {
		t.Fatalf("update %s: %v", env, failure)
	}
	return changed
}

func setValue(t *testing.T, s ModernStore, kind Kind, key, env, value string) {
	t.Helper()
	if _, failure := s.Update(context.Background(), func(e *Editor) (bool, *protocol.Error) { return e.Set(kind, key, env, value) }); failure != nil {
		t.Fatal(failure)
	}
}

func link(env string, shared map[string]string) valuesync.Link {
	records := map[string]valuesync.Fingerprint{}
	for key, value := range shared {
		records[key] = valuesync.FingerprintOf(value)
	}
	return valuesync.Link{Provider: "fake", Env: env, Remote: valuesync.Remote{Host: "https://remote.example", ProjectID: "p", Env: "dev", Path: "/"}, Records: records}
}

func linksFile(t *testing.T, s ModernStore) (string, []byte) {
	t.Helper()
	p, exists, err := s.readPublicHeld()
	if err != nil || !exists {
		t.Fatal("profile", exists, err)
	}
	path := filepath.Join(s.root(), filepath.FromSlash(valuesync.LinksPath(p.ID)))
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return path, raw
}

func TestSyncSavesValuesAndLinksTogether(t *testing.T) {
	s, _, _ := syncStore(t)
	setValue(t, s, Variable, "URL", "local", "https://local.example")
	setValue(t, s, Secret, "ONLY_COMMON", "", "common")
	changed := updateSync(t, s, "local", func(state *SyncState, editor *Editor) *protocol.Error {
		if len(state.Values) != 1 || state.Values["URL"].Kind != Variable || len(state.Links) != 0 {
			t.Errorf("first state: %+v", state)
		}
		state.Links = append(state.Links, link("local", map[string]string{"TOKEN": "synthetic-pulled"}))
		_, failure := editor.Set(Secret, "TOKEN", "local", "synthetic-pulled")
		return failure
	})
	state := readSync(t, s, "local")
	if !changed || state.Values["TOKEN"].Text != "synthetic-pulled" || len(state.Links) != 1 || len(state.Links[0].Records) != 1 {
		t.Fatalf("changed=%v state=%+v", changed, state)
	}
	if common := readSync(t, s, ""); len(common.Values) != 1 || common.Values["ONLY_COMMON"].Text != "common" || len(common.Links) != 1 {
		t.Errorf("common state: %+v", common)
	}
	_, raw := linksFile(t, s)
	if bytes.Contains(raw, []byte("synthetic-pulled")) || !bytes.Contains(raw, []byte(`"TOKEN"`)) {
		t.Error("links file must name the key and hide its value")
	}
	if updateSync(t, s, "local", func(*SyncState, *Editor) *protocol.Error { return nil }) {
		t.Error("an empty update reported a change")
	}
	// A record alone may change without touching the value document.
	before, _ := os.ReadFile(filepath.Join(s.root(), "profiles", "vault-catalog.json"))
	if !updateSync(t, s, "local", func(state *SyncState, _ *Editor) *protocol.Error {
		state.Links[0].LastSyncedAt = 7
		return nil
	}) {
		t.Error("a changed link was not reported")
	}
	after, _ := os.ReadFile(filepath.Join(s.root(), "profiles", "vault-catalog.json"))
	if readSync(t, s, "local").Links[0].LastSyncedAt != 7 || len(before) == 0 || !bytes.Equal(before, after) {
		t.Error("saving only a link must keep the values")
	}
	if !updateSync(t, s, "local", func(state *SyncState, _ *Editor) *protocol.Error {
		state.Links = nil
		return nil
	}) {
		t.Error("removing the link was not reported")
	}
	if _, raw = linksFile(t, s); raw != nil {
		t.Error("the last link left a file behind")
	}
}

func TestSyncNeedsVaultAndEnvironment(t *testing.T) {
	ctx := context.Background()
	noVault := ModernStore{Directory: filepath.Join(privateTempDir(t), "profiles"), Profile: "app"}
	nothing := func(*SyncState, *Editor) *protocol.Error { t.Error("change ran"); return nil }
	if _, failure := noVault.ReadSync(ctx, ""); failure == nil || failure.Code != vault.ErrKeyMissing.Error() {
		t.Errorf("read without a vault: %v", failure)
	}
	if _, failure := noVault.UpdateSync(ctx, "", nothing); failure == nil || failure.Code != vault.ErrKeyMissing.Error() {
		t.Errorf("update without a vault: %v", failure)
	}
	s, _, _ := syncStore(t)
	if _, failure := s.ReadSync(ctx, "absent"); failure == nil || failure.Code != "env_not_found" {
		t.Errorf("read of an unknown environment: %v", failure)
	}
	if _, failure := s.UpdateSync(ctx, "absent", nothing); failure == nil || failure.Code != "env_not_found" {
		t.Errorf("update of an unknown environment: %v", failure)
	}
}

func TestSyncLinksProfileWithoutValues(t *testing.T) {
	s, _, _ := syncStore(t)
	s.Profile = "fresh"
	if !updateSync(t, s, "", func(state *SyncState, _ *Editor) *protocol.Error {
		state.Links = append(state.Links, link("", nil))
		return nil
	}) {
		t.Fatal("link was not saved")
	}
	setValue(t, s, Secret, "TOKEN", "", "synthetic-first")
	if state := readSync(t, s, ""); len(state.Links) != 1 || len(state.Values) != 1 {
		t.Errorf("the first secret lost the link: %+v", state)
	}
}

// A change by another command between reading and saving must be seen.
func TestSyncDecidesAgainAfterChange(t *testing.T) {
	ctx := context.Background()
	for name, interfere := range map[string]func(*testing.T, ModernStore){
		"value": func(t *testing.T, s ModernStore) { setValue(t, s, Secret, "TOKEN", "", "changed-meanwhile") },
		"link": func(t *testing.T, s ModernStore) {
			master, vaultID, err := s.scope(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer master.Destroy()
			p, _, err := s.readPublicHeld()
			if err != nil {
				t.Fatal(err)
			}
			data, err := valuesync.Links{link("", map[string]string{"TOKEN": "changed-meanwhile"})}.Seal(ctx, master, vaultID, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			release, err := maintenance.AcquireExclusive(ctx, s.root())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if err = maintenance.Replace(s.root(), map[string][]byte{valuesync.LinksPath(p.ID): data}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := syncStore(t)
			setValue(t, s, Secret, "TOKEN", "", "before")
			updateSync(t, s, "", func(state *SyncState, _ *Editor) *protocol.Error {
				state.Links = append(state.Links, link("", map[string]string{"TOKEN": "before"}))
				return nil
			})
			paused := s
			paused.beforeCommit = func() { interfere(t, s) }
			runs, seen := 0, false
			updateSync(t, paused, "", func(state *SyncState, editor *Editor) *protocol.Error {
				runs++
				seen = state.Values["TOKEN"].Text == "changed-meanwhile" || state.Links[0].Records["TOKEN"] == valuesync.FingerprintOf("changed-meanwhile")
				state.Links[0].LastSyncedAt = 9
				_, failure := editor.Set(Secret, "OTHER", "", "added")
				return failure
			})
			if runs != 2 || !seen {
				t.Errorf("change ran %d times, saw the new state: %v", runs, seen)
			}
		})
	}
}

func TestSyncFailureKeepsBoth(t *testing.T) {
	s, _, _ := syncStore(t)
	setValue(t, s, Secret, "TOKEN", "", "before")
	// The links directory cannot be created, so the commit has to fail.
	if err := os.WriteFile(filepath.Join(s.root(), valuesync.LinksDirectory), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, failure := s.UpdateSync(context.Background(), "", func(state *SyncState, editor *Editor) *protocol.Error {
		state.Links = append(state.Links, link("", map[string]string{"TOKEN": "after"}))
		_, failure := editor.Set(Secret, "TOKEN", "", "after")
		return failure
	})
	if err := os.Remove(filepath.Join(s.root(), valuesync.LinksDirectory)); err != nil {
		t.Fatal(err)
	}
	if state := readSync(t, s, ""); failure == nil || state.Values["TOKEN"].Text != "before" || len(state.Links) != 0 {
		t.Errorf("after %v: %+v", failure, state)
	}
}

func TestChangedLinksFileStopsSync(t *testing.T) {
	s, _, _ := syncStore(t)
	updateSync(t, s, "", func(state *SyncState, _ *Editor) *protocol.Error {
		state.Links = append(state.Links, link("", nil))
		return nil
	})
	path, raw := linksFile(t, s)
	if err := os.WriteFile(path, bytes.Replace(raw, []byte("remote.example"), []byte("other1.example"), 1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, failure := s.ReadSync(context.Background(), ""); failure == nil || failure.Code != vault.ErrIntegrity.Error() {
		t.Errorf("read: %v", failure)
	}
	if _, failure := s.UpdateSync(context.Background(), "", func(*SyncState, *Editor) *protocol.Error { t.Error("change ran"); return nil }); failure == nil || failure.Code != vault.ErrIntegrity.Error() {
		t.Errorf("update: %v", failure)
	}
}

func TestRemovingEnvironmentRemovesItsLinks(t *testing.T) {
	ctx := context.Background()
	for _, managed := range []bool{false, true} {
		t.Run(fmt.Sprintf("managed=%v", managed), func(t *testing.T) {
			s, _, _ := syncStore(t)
			updateSync(t, s, "", func(state *SyncState, _ *Editor) *protocol.Error {
				state.Links = append(state.Links, link("", map[string]string{"A": "a"}), link("local", map[string]string{"B": "b"}))
				return nil
			})
			change := Change{Action: "env.remove", Env: "local"}
			var failure *protocol.Error
			if managed {
				view, e := s.Inspect(ctx, "")
				if e != nil {
					t.Fatal(e)
				}
				change.Revision, change.RequestID = view.Revision, "00000000-0000-4000-8000-000000000511"
				_, failure = s.Apply(ctx, change)
			} else {
				_, failure = s.Mutate(ctx, change, nil)
			}
			if failure != nil {
				t.Fatal(failure)
			}
			if links := readSync(t, s, "").Links; len(links) != 1 || links[0].Env != "" || len(links[0].Records) != 1 {
				t.Errorf("links after removal: %+v", links)
			}
		})
	}
}

func TestRestoredProfileStartsUnlinked(t *testing.T) {
	ctx := context.Background()
	s, files, master := syncStore(t)
	setValue(t, s, Secret, "TOKEN", "", "kept")
	updateSync(t, s, "", func(state *SyncState, _ *Editor) *protocol.Error {
		state.Links = append(state.Links, link("", map[string]string{"TOKEN": "kept"}))
		return nil
	})
	old, _ := linksFile(t, s)
	release, err := maintenance.AcquireExclusive(ctx, s.root())
	if err != nil {
		t.Fatal(err)
	}
	archive, err := files.LogicalSnapshotHeld(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(archive, []byte("remote.example")) {
		t.Error("the backup contains a link")
	}
	replacement, err := PrepareVaultRestoreHeld(ctx, s.root(), files.VaultID, master, "app", archive)
	if err == nil {
		err = maintenance.Replace(s.root(), replacement)
	}
	release()
	if err != nil {
		t.Fatal(err)
	}
	if state := readSync(t, s, ""); state.Values["TOKEN"].Text != "kept" || len(state.Links) != 0 {
		t.Errorf("restored profile: %+v", state)
	}
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Errorf("the earlier links file is still there: %v", err)
	}
}

// fakeProvider shows that a provider needs no change outside its own code.
type fakeProvider struct{ values map[string]string }

func (f *fakeProvider) Name() string                                          { return "fake" }
func (f *fakeProvider) Title() string                                         { return "Fake" }
func (f *fakeProvider) SignIn(_ context.Context, host string) (string, error) { return host, nil }
func (f *fakeProvider) Projects(context.Context, string) ([]valuesync.Project, error) {
	return []valuesync.Project{{ID: "p", Slug: "p", Name: "P", Envs: []string{"dev"}}}, nil
}
func (f *fakeProvider) Read(context.Context, valuesync.Remote, bool) (map[string]valuesync.RemoteValue, error) {
	result := map[string]valuesync.RemoteValue{}
	for key, text := range f.values {
		result[key] = valuesync.RemoteValue{Text: text}
	}
	return result, nil
}
func (f *fakeProvider) Write(_ context.Context, _ valuesync.Remote, create, update map[string]string) error {
	maps.Copy(f.values, create)
	maps.Copy(f.values, update)
	return nil
}
func (f *fakeProvider) Delete(_ context.Context, _ valuesync.Remote, keys []string) error {
	for _, key := range keys {
		delete(f.values, key)
	}
	return nil
}

func texts(values map[string]SyncValue) map[string]string {
	result := map[string]string{}
	for key, value := range values {
		result[key] = value.Text
	}
	return result
}

// syncOnce runs one command as a pull or push would. A lost push writes the
// remote but never saves its records.
func syncOnce(t *testing.T, s ModernStore, provider valuesync.Provider, r valuesync.Request, lost bool) (blocked bool) {
	t.Helper()
	ctx := context.Background()
	read, err := provider.Read(ctx, valuesync.Remote{}, false)
	if err != nil {
		t.Fatal(err)
	}
	remote := map[string]string{}
	for key, value := range read {
		remote[key] = value.Text
	}
	state := readSync(t, s, "")
	items, blocked := valuesync.Plan(r, *state.Links.Find("fake", ""), texts(state.Values), remote)
	if blocked {
		return true
	}
	toVault := r.Operation == valuesync.Pull || r.Operation == valuesync.PullKey
	if !toVault {
		create, update, remove := map[string]string{}, map[string]string{}, []string{}
		for _, item := range items {
			switch item.Action {
			case valuesync.Add:
				create[item.Key] = state.Values[item.Key].Text
			case valuesync.Update:
				update[item.Key] = state.Values[item.Key].Text
			case valuesync.Delete:
				remove = append(remove, item.Key)
			}
		}
		if err := provider.Write(ctx, valuesync.Remote{}, create, update); err != nil {
			t.Fatal(err)
		}
		if err := provider.Delete(ctx, valuesync.Remote{}, remove); err != nil {
			t.Fatal(err)
		}
		if lost {
			return false
		}
	}
	updateSync(t, s, "", func(current *SyncState, editor *Editor) *protocol.Error {
		records := current.Links.Find("fake", "").Records
		for _, item := range items {
			value := current.Values[item.Key].Text
			if toVault && (item.Action == valuesync.Add || item.Action == valuesync.Update) {
				value = remote[item.Key]
				if _, failure := editor.Set(Secret, item.Key, "", value); failure != nil {
					return failure
				}
			}
			switch item.Record {
			case valuesync.SaveRecord:
				records[item.Key] = valuesync.FingerprintOf(value)
			case valuesync.DropRecord:
				delete(records, item.Key)
			}
		}
		return nil
	})
	return false
}

// Two computers and people editing the remote directly, in random order. No
// command may replace a value that changed since that computer last synced it,
// or touch a key that it does not share.
func TestRandomSyncBetweenTwoComputers(t *testing.T) {
	for seed := range uint64(4) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			random := rand.New(rand.NewPCG(seed, 1))
			provider := &fakeProvider{values: map[string]string{}}
			computers := make([]ModernStore, 2)
			for i := range computers {
				computers[i], _, _ = syncStore(t)
				updateSync(t, computers[i], "", func(state *SyncState, _ *Editor) *protocol.Error {
					state.Links = append(state.Links, link("", nil))
					return nil
				})
			}
			keys := []string{"A", "B", "C"}
			pick := func() string { return keys[random.IntN(len(keys))] }
			text := func() string { return fmt.Sprintf("v%d", random.IntN(4)) }
			done := map[string]int{}
			for step := range 120 {
				s := computers[random.IntN(2)]
				switch random.IntN(8) {
				case 0, 1:
					setValue(t, s, Secret, pick(), "", text())
					continue
				case 2:
					if _, failure := s.Update(context.Background(), func(e *Editor) (bool, *protocol.Error) { return e.Unset(Secret, pick(), "") }); failure != nil && failure.Code != "key_not_found" {
						t.Fatal(failure)
					}
					continue
				case 3:
					if random.IntN(3) == 0 {
						delete(provider.values, pick())
					} else {
						provider.values[pick()] = text()
					}
					continue
				}
				r := valuesync.Request{Operation: valuesync.Operation(random.IntN(5)), Keys: []string{pick()}, All: random.IntN(3) == 0, Overwrite: random.IntN(4) == 0}
				if r.Operation == valuesync.Pull || r.Operation == valuesync.Push || r.Operation == valuesync.PushDelete {
					r.All = false
				}
				before, remoteBefore := readSync(t, s, ""), maps.Clone(provider.values)
				blocked := syncOnce(t, s, provider, r, random.IntN(6) == 0)
				after := readSync(t, s, "")
				done[fmt.Sprint(r.Operation, blocked)]++
				name := fmt.Sprintf("step %d %+v", step, r)
				if blocked && (!maps.Equal(texts(before.Values), texts(after.Values)) || !maps.Equal(remoteBefore, provider.values) || !before.Links.Equal(after.Links)) {
					t.Fatalf("%s: a stopped command changed something", name)
				}
				records := before.Links[0].Records
				named := r.Operation != valuesync.Pull && r.Operation != valuesync.Push
				for _, key := range keys {
					record, shared := records[key]
					if old, had := before.Values[key]; had && after.Values[key].Text != old.Text {
						if !shared && !named || !r.Overwrite && (!shared || valuesync.FingerprintOf(old.Text) != record) {
							t.Fatalf("%s: replaced the changed vault value of %s", name, key)
						}
					}
					if old, had := remoteBefore[key]; had && provider.values[key] != old {
						if !shared && !named || !r.Overwrite && (!shared || valuesync.FingerprintOf(old) != record) {
							t.Fatalf("%s: replaced the changed remote value of %s", name, key)
						}
					}
					if named && !r.All && !slices.Contains(r.Keys, key) && (after.Values[key].Text != before.Values[key].Text || provider.values[key] != remoteBefore[key]) {
						t.Fatalf("%s: changed %s, which was not named", name, key)
					}
				}
			}
			// Choosing one side for every key must bring both computers together.
			syncOnce(t, computers[0], provider, valuesync.Request{Operation: valuesync.PushKey, All: true, Overwrite: true}, false)
			for _, s := range computers {
				if syncOnce(t, s, provider, valuesync.Request{Operation: valuesync.PullKey, All: true, Overwrite: true}, false) {
					t.Fatal("overwriting everything was stopped")
				}
				state := readSync(t, s, "")
				for key, value := range provider.values {
					if state.Values[key].Text != value || state.Links[0].Records[key] != valuesync.FingerprintOf(value) {
						t.Errorf("%s did not end up in sync", key)
					}
				}
			}
			if len(done) < 7 {
				t.Errorf("too few kinds of commands ran: %v", done)
			}
		})
	}
}
