package values

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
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
	// The links directory becomes unusable after the decision, so the commit
	// has to fail.
	failing := s
	failing.beforeCommit = func() {
		if err := os.WriteFile(filepath.Join(s.root(), valuesync.LinksDirectory), nil, 0600); err != nil {
			t.Error(err)
		}
	}
	_, failure := failing.UpdateSync(context.Background(), "", func(state *SyncState, editor *Editor) *protocol.Error {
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
	if _, failure := s.ReadSync(context.Background(), ""); !LinksUnreadable(failure) || failure.Code != "invalid_storage" {
		t.Errorf("read: %v", failure)
	}
	if _, failure := s.UpdateSync(context.Background(), "", func(*SyncState, *Editor) *protocol.Error { t.Error("change ran"); return nil }); !LinksUnreadable(failure) {
		t.Errorf("update: %v", failure)
	}
}

func TestUnreadableLinksCanBeDiscarded(t *testing.T) {
	ctx := context.Background()
	s, _, _ := syncStore(t)
	setValue(t, s, Secret, "TOKEN", "", "kept")
	updateSync(t, s, "", func(state *SyncState, _ *Editor) *protocol.Error {
		state.Links = append(state.Links, link("", map[string]string{"TOKEN": "kept"}), link("local", nil))
		return nil
	})
	path, intact := linksFile(t, s)
	if changed, failure := s.DiscardLinks(ctx); changed || failure != nil {
		t.Fatalf("a readable file: %v, %v", changed, failure)
	}
	if _, raw := linksFile(t, s); !bytes.Equal(raw, intact) {
		t.Fatal("a readable file changed")
	}
	if err := os.WriteFile(path, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, failure := s.OutlineSync(ctx, ""); !LinksUnreadable(failure) {
		t.Errorf("outline: %v", failure)
	}
	// The environment goes away although its link cannot be read.
	if _, failure := s.Mutate(ctx, Change{Action: "env.remove", Env: "local"}, nil); failure != nil {
		t.Errorf("remove an environment: %v", failure)
	}
	if _, raw := linksFile(t, s); string(raw) != "damaged" {
		t.Errorf("removing an environment changed the file to %q", raw)
	}
	if changed, failure := s.DiscardLinks(ctx); !changed || failure != nil {
		t.Fatalf("discard: %v, %v", changed, failure)
	}
	if _, raw := linksFile(t, s); raw != nil {
		t.Errorf("file after discard: %q", raw)
	}
	if state := readSync(t, s, ""); len(state.Links) != 0 || state.Values["TOKEN"].Text != "kept" {
		t.Errorf("after discard: %+v", state)
	}
}

// Older devtools do not know links, so they remove an environment without them.
func TestLinkOfRemovedEnvironmentIsIgnored(t *testing.T) {
	s, _, _ := syncStore(t)
	updateSync(t, s, "", func(state *SyncState, _ *Editor) *protocol.Error {
		state.Links = append(state.Links, link("", nil), link("removed", nil))
		return nil
	})
	if outline, failure := s.OutlineSync(context.Background(), ""); failure != nil || len(outline.Links) != 1 || outline.Links[0].Env != "" {
		t.Errorf("outline %+v, %v", outline.Links, failure)
	}
	updateSync(t, s, "", func(*SyncState, *Editor) *protocol.Error { return nil })
	if links := readSync(t, s, "").Links; len(links) != 1 || links[0].Env != "" {
		t.Errorf("the next change keeps %+v", links)
	}
}

func TestSyncNamesInheritedKeys(t *testing.T) {
	s, _, _ := syncStore(t)
	setValue(t, s, Secret, "COMMON", "", "1")
	setValue(t, s, Secret, "BOTH", "", "1")
	setValue(t, s, Secret, "BOTH", "local", "2")
	setValue(t, s, Secret, "OWN", "local", "2")
	if state := readSync(t, s, "local"); !state.Inherited["COMMON"] || state.Inherited["BOTH"] || state.Inherited["OWN"] {
		t.Errorf("inherited in local: %v", state.Inherited)
	}
	if state := readSync(t, s, ""); len(state.Inherited) != 0 {
		t.Errorf("inherited in common: %v", state.Inherited)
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
