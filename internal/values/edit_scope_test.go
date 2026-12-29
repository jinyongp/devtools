package values

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/vault"
)

func TestEditScopeBindsLayerSourceExpiryAndIncarnation(t *testing.T) {
	s := ModernStore{Profile: "app", Directory: filepath.Join(privateTempDir(t), "profiles")}
	p, _ := vault.NewProfile("app")
	now := time.Unix(100, 0)
	scope := func() *valueScope { return s.editScope(p, true, now) }
	slot := func(env string) string { return scope().slot("K", env, true) }
	p.Envs = []string{"dev", "test"}
	missing := slot("dev")
	p.Values = []vault.Value{{ID: "one", Name: "K", Kind: vault.Public}}
	registered := slot("dev")
	if missing == registered {
		t.Fatal("registration hidden")
	}
	v := &p.Values[0]
	v.Slots = []vault.Slot{{ID: "common", Version: "v1"}}
	inherited, exact := slot("dev"), scope().slot("K", "dev", false)
	v.Slots[0].Version = "v2"
	if inherited == slot("dev") || registered != exact || scope().slot("K", "dev", false) != exact {
		t.Fatal("wrong source")
	}
	expires := int64(101)
	v.Slots = append(v.Slots, vault.Slot{ID: "override", Env: "dev", Version: "own", ExpiresAt: &expires})
	own := slot("dev")
	v.Slots[0].Version = "v3"
	v.Slots = append(v.Slots, vault.Slot{ID: "test", Env: "test", Version: "test"})
	if slot("dev") != own {
		t.Fatal("unrelated slot invalidated override")
	}
	now = time.Unix(101, 0)
	if own == slot("dev") {
		t.Fatal("missed expiry")
	}
	for _, change := range []func(){func() { v.Kind = vault.Secret }, func() { v.ID = "other" }, func() { v.Slots[1].ID = "new" }, func() { p.KeyEpoch++ }, func() { p.Generation = "new" }} {
		old := slot("dev")
		change()
		if old == slot("dev") {
			t.Fatal("identity change hidden")
		}
	}
	v.Slots[1].Ciphertext = []byte("synthetic-secret")
	old := slot("dev")
	v.Slots[1].Ciphertext = []byte("different")
	if old != slot("dev") {
		t.Fatal("token depends on secret content")
	}
}

func TestInspectTargetUsesMetadataOnly(t *testing.T) {
	ctx := context.Background()
	s := ModernStore{Directory: filepath.Join(privateTempDir(t), "profiles"), Profile: "app"}
	read := func() ManagedView {
		out, e := s.InspectTarget(ctx, "", "TOKEN", "", "")
		if e != nil {
			t.Fatal(e)
		}
		return out
	}
	absent := read()
	if absent.EditToken == "" || absent.EditToken != read().EditToken {
		t.Fatal("unstable absence")
	}
	root, _, _, _ := vaultSnapshotFixture(t, 0)
	s.Directory = filepath.Join(root, "profiles")
	locked := read()
	body, _ := json.Marshal(locked)
	if locked.IntegrityVerified || locked.EditToken == absent.EditToken || strings.Contains(string(body), "ciphertext") {
		t.Fatal("metadata authority")
	}
}
