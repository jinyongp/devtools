package values

import (
	"context"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/vault"
)

// ProfileIdentity reads a profile's ID and storage generation without
// unlocking the vault: both are plain fields of the stored document, and a
// restore under any name gives the profile new ones. ok is false while the
// profile has stored no values yet. The fields are not authenticated here;
// callers use them to keep records apart, not to grant access.
func ProfileIdentity(ctx context.Context, root, name string) (identity vault.InputIdentity, ok bool, err error) {
	release, err := maintenance.AcquireQuery(ctx, root)
	if err != nil {
		return identity, false, err
	}
	defer release()
	raw, err := profilekey.Snapshot(filepath.Join(root, "profiles"), name, "values", vault.MaxDocumentBytes)
	if err != nil || raw == nil {
		return identity, false, err
	}
	defer clear(raw)
	p, err := decodeCurrentProfile(raw, name)
	if err != nil {
		return identity, false, err
	}
	return vault.InputIdentity{ProfileID: p.ID, StorageGeneration: p.Generation}, true, nil
}
