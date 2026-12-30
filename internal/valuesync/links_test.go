package valuesync

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/vault"
)

func testLinks() Links {
	return Links{
		{Provider: "infisical", Env: "staging", Remote: Remote{Host: "https://app.example", ProjectID: "id-1", Project: "shop", Name: "Shop", Env: "staging", Path: "/"}, LastSyncedAt: 20, Records: map[string]Fingerprint{}},
		{Provider: "infisical", Remote: Remote{Host: "https://app.example", ProjectID: "id-1", Project: "shop", Name: "Shop", Env: "dev", Path: "/"}, LastSyncedAt: 10, Records: map[string]Fingerprint{"B_KEY": FingerprintOf("two"), "A_KEY": FingerprintOf("synthetic-value")}},
	}
}

func testKey(t *testing.T) (*vault.Material, string, string) {
	t.Helper()
	master, err := vault.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(master.Destroy)
	vaultID, err := vault.NewID()
	if err != nil {
		t.Fatal(err)
	}
	profileID, err := vault.NewID()
	if err != nil {
		t.Fatal(err)
	}
	return master, vaultID, profileID
}

func TestLinksSealAndOpen(t *testing.T) {
	ctx := context.Background()
	master, vaultID, profileID := testKey(t)
	data, err := testLinks().Seal(ctx, master, vaultID, profileID)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(ctx, master, vaultID, profileID, data)
	if err != nil || !opened.Equal(testLinks()) || len(opened) != 2 {
		t.Fatalf("opened %+v: %v", opened, err)
	}
	record := FingerprintOf("synthetic-value")
	for _, hidden := range [][]byte{[]byte("synthetic-value"), record[:], []byte(base64.StdEncoding.EncodeToString(record[:]))} {
		if bytes.Contains(data, hidden) {
			t.Error("a value or its fingerprint is readable")
		}
	}
	// A locked vault can still show the destination and the shared keys.
	readable, err := Inspect(data, profileID)
	if err != nil || len(readable) != 2 || readable[0].Remote.Env != "dev" || !slices.Equal(readable[0].Keys, []string{"A_KEY", "B_KEY"}) {
		t.Fatalf("readable part %+v: %v", readable, err)
	}
	empty, err := (Links{}).Seal(ctx, master, vaultID, profileID)
	if err != nil {
		t.Fatal(err)
	}
	if links, err := Open(ctx, master, vaultID, profileID, empty); err != nil || len(links) != 0 {
		t.Fatalf("no links: %+v %v", links, err)
	}
}

func TestLinksRejectChanges(t *testing.T) {
	ctx := context.Background()
	master, vaultID, profileID := testKey(t)
	data, err := testLinks().Seal(ctx, master, vaultID, profileID)
	if err != nil {
		t.Fatal(err)
	}
	other, _, otherProfile := testKey(t)
	for name, change := range map[string][2]string{
		"destination": {`"project_id":"id-1"`, `"project_id":"id-2"`},
		"host":        {"https://app.example", "https://other.example"},
		"key":         {`"A_KEY"`, `"C_KEY"`},
		"time":        {`"last_synced_at":10`, `"last_synced_at":11`},
	} {
		changed := strings.Replace(string(data), change[0], change[1], 1)
		if changed == string(data) {
			t.Fatalf("%s was not changed", name)
		}
		if _, err := Open(ctx, master, vaultID, profileID, []byte(changed)); !errors.Is(err, vault.ErrIntegrity) {
			t.Errorf("changed %s: %v", name, err)
		}
	}
	if _, err := Open(ctx, master, vaultID, otherProfile, data); !errors.Is(err, vault.ErrIntegrity) {
		t.Errorf("links of another profile: %v", err)
	}
	if _, err := Open(ctx, other, vaultID, profileID, data); !errors.Is(err, vault.ErrIntegrity) {
		t.Errorf("another vault key: %v", err)
	}
	newer := strings.Replace(string(data), `"value_links_format":1`, `"value_links_format":2`, 1)
	if _, err := Inspect([]byte(newer), profileID); !errors.Is(err, vault.ErrInvalid) {
		t.Errorf("unknown format: %v", err)
	}
	twice := append(testLinks(), Link{Provider: "infisical", Records: map[string]Fingerprint{}})
	if _, err := twice.Seal(ctx, master, vaultID, profileID); !errors.Is(err, vault.ErrInvalid) {
		t.Errorf("two links for one environment: %v", err)
	}
}

func TestLinksFindAndRemove(t *testing.T) {
	links := testLinks()
	links.Find("infisical", "").Records["C_KEY"] = FingerprintOf("three")
	if len(links[1].Records) != 3 || links.Find("other", "") != nil || links.Find("infisical", "prod") != nil {
		t.Fatalf("found the wrong link: %+v", links)
	}
	kept := links.Without(func(link Link) bool { return link.Env == "staging" })
	if len(kept) != 1 || kept[0].Env != "" || len(links) != 2 {
		t.Fatalf("kept %+v of %+v", kept, links)
	}
}
