package values

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/vault"
)

// ModernStore owns the current logical profile format. Public-only roots need
// no key setup. Once the shared vault exists, authenticated writes acquire its
// reusable session key before disk locks; reads remain metadata/public only.
type ModernStore struct {
	Invocation protocol.InvocationContext
	Directory  string
	Profile    string
	Master     func(context.Context) (*vault.Material, error)
	// WriteMaster also binds commit authority to the original session epoch.
	WriteMaster func(context.Context) (*vault.Material, func(context.Context) error, error)
	// Test seam after candidate computation, before commit lease acquisition.
	beforeCommit func()
	// Test-only source for generated secret bytes, separate from slot crypto/IDs.
	generateReader io.Reader
	// Test-only clock for generation's precondition and final expiry fence.
	generateNow func() time.Time
	// Optional scoped measurement seam; never included in CLI responses.
	observe func(string, time.Duration)
}

func (s ModernStore) root() string { return maintenance.Root(s.Directory) }
func (s ModernStore) scope(ctx context.Context) (*vault.Material, string, error) {
	slot, err := (vault.KeyFileStore{Directory: filepath.Join(s.root(), "vault")}).Read()
	if errors.Is(err, vault.ErrKeyMissing) {
		return nil, "", missingKey(s.root())
	}
	if err != nil {
		return nil, "", err
	}
	if s.Master == nil {
		return nil, "", vault.ErrLocked
	}
	master, err := s.Master(ctx)
	if err != nil {
		return nil, "", err
	}
	raw := master.CopyBytes()
	valid := len(raw) == 32
	clear(raw)
	if !valid {
		master.Destroy()
		return nil, "", vault.ErrLocked
	}
	return master, slot.VaultID, nil
}

// missingKey tells a lost key from a vault that was never set up, for which it
// returns nil. The caller found no key slot.
func missingKey(root string) error {
	if _, protected, err := maintenance.ProtectedRootHeld(root); err != nil {
		return vault.ErrRecovery
	} else if protected {
		return vault.ErrKeyMissing
	}
	if _, err := os.Lstat(filepath.Join(root, "profiles", "vault-catalog.json")); err == nil {
		return vault.ErrKeyMissing
	} else if !errors.Is(err, os.ErrNotExist) {
		return vault.ErrRecovery
	}
	return nil
}

func (s ModernStore) readPublicHeld() (*vault.Profile, bool, error) {
	raw, err := profilekey.Snapshot(s.Directory, s.Profile, "values", vault.MaxDocumentBytes)
	if err != nil {
		if errors.Is(err, profilekey.ErrMigrationRequired) {
			return nil, false, err
		}
		return nil, false, vault.ErrRecovery
	}
	if raw == nil {
		p, err := vault.NewProfile(s.Profile)
		return p, false, err
	}
	defer clear(raw)
	p, err := decodeCurrentProfile(raw, s.Profile)
	return p, true, err
}
func (s ModernStore) readHeld(ctx context.Context, master *vault.Material, vaultID string) (*vault.Profile, *vault.Material, bool, error) {
	if master == nil {
		// Protection may have been initialized after scope() but before this
		// disk gate. Retry with an authenticated session instead of publishing
		// unsigned state or creating a raw receipt key in the protected root.
		if _, protected, err := maintenance.ProtectedRootHeld(s.root()); err != nil {
			return nil, nil, false, vault.ErrRecovery
		} else if protected {
			return nil, nil, false, vault.ErrInputChanged
		}
		if _, err := (vault.KeyFileStore{Directory: filepath.Join(s.root(), "vault")}).Read(); err == nil {
			return nil, nil, false, vault.ErrInputChanged
		} else if !errors.Is(err, vault.ErrKeyMissing) {
			return nil, nil, false, err
		}
		p, exists, err := s.readPublicHeld()
		if err != nil {
			return nil, nil, exists, err
		}
		if p.Sealed {
			return nil, nil, exists, vault.ErrKeyMissing
		}
		if err = p.Verify(nil); err != nil {
			return nil, nil, exists, err
		}
		return p, nil, exists, nil
	}
	p, key, err := (vault.FileStore{Root: s.root(), VaultID: vaultID, CatalogKey: master}).ReadAnyWithMasterHeld(ctx, s.Profile, master)
	if err != nil {
		if err.Error() != "profile_not_found" {
			return nil, nil, true, err
		}
		p, err = vault.NewProfile(s.Profile)
		return p, nil, false, err
	}
	return p, key, true, nil
}
func metadataState(p *vault.Profile) (*State, error) {
	// DecodeProfile validated structure. Secret plaintext is neither requested
	// from the session nor recovered for list/get/locked metadata responses.
	state := newState(p.Name)
	state.sealedUnverified = p.Sealed
	for _, env := range p.Envs {
		state.Envs[env] = true
	}
	state.expiries = map[string]map[string]int64{}
	for _, value := range p.Values {
		entry := &entry{Kind: Kind(value.Kind), Envs: map[string]string{}}
		for _, slot := range value.Slots {
			text := ""
			if value.Kind == vault.Public {
				text = *slot.PublicValue
			}
			if slot.Env == "" {
				entry.Common = &text
			} else {
				entry.Envs[slot.Env] = text
			}
			if slot.ExpiresAt != nil {
				if state.expiries[value.Name] == nil {
					state.expiries[value.Name] = map[string]int64{}
				}
				state.expiries[value.Name][slot.Env] = *slot.ExpiresAt
			}
		}
		state.Keys[value.Name] = entry
	}
	return state, nil
}
func (s ModernStore) Read(ctx context.Context) (*State, *protocol.Error) {
	if !project.ValidProfile(s.Profile) {
		return nil, protocol.NewError("invalid_argument", "Invalid profile identifier.", 2, nil)
	}

	release, err := maintenance.AcquireShared(ctx, s.root())
	if err != nil {
		return nil, VaultError(ctx, err)
	}
	defer release()
	return s.ReadHeld(ctx)
}
func (s ModernStore) ReadHeld(ctx context.Context) (*State, *protocol.Error) {
	if !project.ValidProfile(s.Profile) {
		return nil, protocol.NewError("invalid_argument", "Invalid profile identifier.", 2, nil)
	}

	if err := ctx.Err(); err != nil {
		return nil, VaultError(ctx, err)
	}
	raw, err := profilekey.Snapshot(s.Directory, s.Profile, "values", vault.MaxDocumentBytes)
	if err != nil {
		return nil, storageErrorAt("read_profile", err)
	}
	defer clear(raw)
	return metadataFromRaw(raw, s.Profile)
}
func metadataFromRaw(raw []byte, profile string) (*State, *protocol.Error) {
	ctx := context.Background()
	if raw == nil {
		return newState(profile), nil
	}
	p, err := decodeCurrentProfile(raw, profile)
	if err == nil {
		if p.Name != profile {
			return nil, VaultError(ctx, vault.ErrIntegrity)
		}
		state, e := metadataState(p)
		if e != nil {
			return nil, VaultError(ctx, e)
		}
		return state, nil
	}
	return nil, VaultError(ctx, err)
}
func hasSecret(state *State) bool {
	for _, entry := range state.Keys {
		if entry.Kind == Secret {
			return true
		}
	}
	return false
}

func (s ModernStore) publishHeld(ctx context.Context, p *vault.Profile, key, master *vault.Material, vaultID string) error {
	publish, err := s.preparePublication(p, key, master, vaultID)
	if err != nil {
		return err
	}
	return publish(ctx, nil)
}

func (s ModernStore) preparePublication(p *vault.Profile, key, master *vault.Material, vaultID string) (func(context.Context, map[string][]byte) error, error) {
	if master != nil {
		return (vault.FileStore{Root: s.root(), VaultID: vaultID, CatalogKey: master}).PrepareManaged(p, key)
	}
	if p.Sealed {
		return nil, vault.ErrLocked
	}
	data, err := p.Encode()
	if err != nil {
		return nil, err
	}
	header := *p
	return func(ctx context.Context, extra map[string][]byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		files, err := profilekey.Replacement(s.Directory, s.Profile, "values", data)
		if err != nil {
			return vault.ErrRecovery
		}
		if err = vault.AddCommitHint(files, &header); err != nil {
			return err
		}
		for path, body := range extra {
			if _, exists := files[path]; exists {
				return vault.ErrInvalid
			}
			files[path] = body
		}
		return maintenance.Replace(s.root(), files)
	}, nil
}

var errUnchanged = errors.New("mutation unchanged")

func (s ModernStore) Update(ctx context.Context, change func(*Editor) (bool, *protocol.Error)) (resultChanged bool, condition *protocol.Error) {
	return s.updateOnce(ctx, change, nil, nil)
}

func (s ModernStore) updateOnce(ctx context.Context, change func(*Editor) (bool, *protocol.Error), check func(*vault.Profile, bool) bool, retry *bool) (resultChanged bool, condition *protocol.Error) {
	defer func() { Recover(condition, s.root(), s.Profile, s.Invocation.Env, "", s.Invocation) }()
	if !project.ValidProfile(s.Profile) {
		return false, protocol.NewError("invalid_argument", "Invalid profile identifier.", 2, nil)
	}

	master, vaultID, validate, err := s.writeScope(ctx)
	if err != nil {
		return false, VaultError(ctx, err)
	}
	defer master.Destroy()
	p, key, base, err := s.readForEdit(ctx, master, vaultID)
	if err != nil {
		return false, VaultError(ctx, err)
	}
	defer key.Destroy()
	defer clear(base.original)
	if check != nil && !check(p, base.exists) {
		return false, failure("revision_conflict", "The selected value or environment changed. Review it before saving.")
	}
	var editor *Editor
	defer func() {
		if editor != nil && editor.promoted {
			editor.key.Destroy()
		}
	}()
	requested := false
	stopPrepare := s.measure("prepare")
	changed, err := p.Batch(ctx, key, func(m *vault.Mutation) error {
		editor = newEditor(ctx, p, m, key, master, vaultID)
		var e *protocol.Error
		requested, e = change(editor)
		if e != nil {
			return e
		}
		if !requested {
			return errUnchanged
		}
		return nil
	})
	stopPrepare()
	if errors.Is(err, errUnchanged) {
		changed = false
		err = nil
	}
	if err != nil {
		if e, ok := err.(*protocol.Error); ok {
			return false, e
		}
		return false, VaultError(ctx, err)
	}
	promoted := changed && editor != nil && editor.promoted
	if promoted {
		key = editor.key
	}
	linked := editor != nil && editor.links.changed()
	var publish func(context.Context, map[string][]byte) error
	if changed || linked && !base.exists {
		publish, err = s.preparePublication(p, key, master, vaultID)
		if err != nil {
			return false, VaultError(ctx, err)
		}
	}
	if s.beforeCommit != nil {
		s.beforeCommit()
	}
	release, err := s.lockCommit(ctx, base, promoted, validate)
	if err != nil {
		return false, VaultError(ctx, err)
	}
	defer release()
	if failure := profilekey.CheckStorageAddress(ctx, s.root(), s.Profile); failure != nil {
		return false, failure
	}
	current, currentKey, currentExists, err := s.readHeld(ctx, master, vaultID)
	if err != nil {
		return false, VaultError(ctx, err)
	}
	currentKey.Destroy()
	if check != nil && !check(current, currentExists) {
		return false, failure("revision_conflict", "The selected value or environment changed. Review it before saving.")
	}
	if e := s.checkBase(base, currentExists); e != nil {
		if retry != nil && e.Code == "revision_conflict" {
			*retry = true
		}
		return false, e
	}
	if !changed && !linked {
		return false, nil
	}
	links, err := s.linkFilesHeld(ctx, editor)
	if errors.Is(err, errLinksChanged) {
		if retry != nil {
			*retry = true
		}
		return false, failure("revision_conflict", "Profile changed during preparation; retry with current state.")
	}
	if err == nil {
		if publish != nil {
			err = publish(ctx, links)
		} else {
			err = maintenance.Replace(s.root(), links)
		}
	}
	if err != nil {
		return false, VaultError(ctx, err)
	}
	return true, nil
}
