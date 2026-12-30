package values

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/vault"
)

// SyncValue is one value stored in the selected environment itself. A value
// inherited from common is not part of the environment.
type SyncValue struct {
	Kind      Kind
	Text      string
	ExpiresAt *int64
}

// SyncState holds what a pull or push compares with the remote. A key has one
// kind in the whole profile, so Kinds also names keys of other environments.
// Inherited names keys that the environment only takes over from common.
type SyncState struct {
	Values    map[string]SyncValue
	Kinds     map[string]Kind
	Inherited map[string]bool
	Links     valuesync.Links
}

// linkEdit carries links through a value update. The committed file must still
// equal the bytes the decision was based on.
type linkEdit struct {
	loaded        bool
	discard       bool // the file cannot be read and goes away
	original      []byte
	before, after valuesync.Links
}

func (l linkEdit) changed() bool { return l.loaded && (l.discard || !l.before.Equal(l.after)) }

const reasonLinksUnreadable = "links_unreadable"

// errLinksUnreadable reports a links file whose content cannot be used. The
// profile is read before its links, so the vault and its key are fine.
var errLinksUnreadable = errors.New(reasonLinksUnreadable)

// LinksUnreadable reports whether DiscardLinks resolves the failure.
func LinksUnreadable(failure *protocol.Error) bool {
	return failure != nil && failure.Details["reason"] == reasonLinksUnreadable
}

func linksError(err error) error {
	if errors.Is(err, vault.ErrIntegrity) || errors.Is(err, vault.ErrInvalid) {
		return errLinksUnreadable
	}
	return err
}

func (s ModernStore) readLinksHeld(profileID string) ([]byte, error) {
	raw, err := maintenance.Read(filepath.Join(s.root(), filepath.FromSlash(valuesync.LinksPath(profileID))), vault.MaxDocumentBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return raw, err
}

// SyncOutline is the readable part of the links and the kinds of all keys.
type SyncOutline struct {
	Links []valuesync.Summary
	Kinds map[string]Kind
}

// OutlineSync needs no key, so it also works while the vault is locked.
func (s ModernStore) OutlineSync(ctx context.Context, env string) (outline SyncOutline, condition *protocol.Error) {
	defer func() { Recover(condition, s.root(), s.Profile, env, "", s.Invocation) }()
	if !project.ValidProfile(s.Profile) {
		return outline, protocol.NewError("invalid_argument", "Invalid profile identifier.", 2, nil)
	}
	release, err := maintenance.AcquireShared(ctx, s.root())
	if err != nil {
		return outline, VaultError(ctx, err)
	}
	defer release()
	p, exists, err := s.readPublicHeld()
	if err != nil {
		return outline, VaultError(ctx, err)
	}
	metadata, err := metadataState(p)
	if err != nil {
		return outline, VaultError(ctx, err)
	}
	if failure := metadata.CheckEnv(env); failure != nil || !exists {
		return outline, failure
	}
	outline.Kinds = map[string]Kind{}
	for _, value := range p.Values {
		outline.Kinds[value.Name] = Kind(value.Kind)
	}
	raw, err := s.readLinksHeld(p.ID)
	if err == nil && raw != nil {
		outline.Links, err = valuesync.Inspect(raw, p.ID)
		err = linksError(err)
	}
	if err != nil {
		return SyncOutline{}, VaultError(ctx, err)
	}
	// Older devtools remove an environment without its link.
	outline.Links = slices.DeleteFunc(outline.Links, func(link valuesync.Summary) bool { return metadata.CheckEnv(link.Env) != nil })
	return outline, nil
}

// CompletionSharedKeys lists the shared keys of env that the vault has or,
// with removed, those it no longer has. Like other completion, it takes no
// lock.
func (s ModernStore) CompletionSharedKeys(env string, removed bool) []string {
	raw, failure := s.completionSnapshot()
	if failure != nil || raw == nil {
		return nil
	}
	defer clear(raw)
	p, err := decodeCurrentProfile(raw, s.Profile)
	if err != nil {
		return nil
	}
	stored := map[string]bool{}
	for _, value := range p.Values {
		for _, slot := range value.Slots {
			stored[value.Name] = stored[value.Name] || slot.Env == env
		}
	}
	data, err := s.readLinksHeld(p.ID)
	if err != nil || data == nil {
		return nil
	}
	links, err := valuesync.Inspect(data, p.ID)
	names := []string{}
	for _, link := range links {
		for _, key := range link.Keys {
			if err == nil && link.Env == env && stored[key] != removed {
				names = append(names, key)
			}
		}
	}
	return names
}

// LockSync lets one pull or push of the profile run at a time. Other commands
// keep reading and changing values meanwhile.
func (s ModernStore) LockSync(ctx context.Context) (func(), *protocol.Error) {
	defer progress.Begin(ctx, "Waiting for another pull or push")()
	release, err := maintenance.LockExclusive(ctx, filepath.Join(s.root(), "vault", "sync-"+profilekey.Key(s.Profile)+".lock"))
	if err != nil {
		return nil, VaultError(ctx, err)
	}
	return release, nil
}

func openLinks(ctx context.Context, raw []byte, master *vault.Material, vaultID, profileID string) (valuesync.Links, error) {
	if raw == nil {
		return valuesync.Links{}, nil
	}
	links, err := valuesync.Open(ctx, master, vaultID, profileID, raw)
	return links, linksError(err)
}

func (s *SyncState) read(p *vault.Profile, m *vault.Mutation, env string) error {
	s.Values, s.Kinds, s.Inherited = map[string]SyncValue{}, map[string]Kind{}, map[string]bool{}
	for _, value := range p.Values {
		s.Kinds[value.Name] = Kind(value.Kind)
		for _, slot := range value.Slots {
			if slot.Env != env {
				if slot.Env == "" {
					s.Inherited[value.Name] = true
				}
				continue
			}
			text, _, err := m.Value(value.Name, env)
			if err != nil {
				return err
			}
			s.Values[value.Name] = SyncValue{Kind: Kind(value.Kind), Text: text, ExpiresAt: slot.ExpiresAt}
		}
		if _, own := s.Values[value.Name]; own {
			delete(s.Inherited, value.Name)
		}
	}
	return nil
}

// ReadSync returns one consistent view of env and the profile's links. It
// needs an unlocked vault because comparing requires the values.
func (s ModernStore) ReadSync(ctx context.Context, env string) (state SyncState, condition *protocol.Error) {
	defer func() { Recover(condition, s.root(), s.Profile, env, "", s.Invocation) }()
	if !project.ValidProfile(s.Profile) {
		return state, protocol.NewError("invalid_argument", "Invalid profile identifier.", 2, nil)
	}
	master, vaultID, err := s.scope(ctx)
	if err == nil && master == nil {
		err = vault.ErrKeyMissing
	}
	if err != nil {
		return state, VaultError(ctx, err)
	}
	defer master.Destroy()
	release, err := maintenance.AcquireShared(ctx, s.root())
	if err != nil {
		return state, VaultError(ctx, err)
	}
	p, key, _, err := s.readHeld(ctx, master, vaultID)
	var raw []byte
	if err == nil {
		raw, err = s.readLinksHeld(p.ID)
	}
	release()
	if err != nil {
		return state, VaultError(ctx, err)
	}
	defer key.Destroy()
	metadata, err := metadataState(p)
	if err != nil {
		return state, VaultError(ctx, err)
	}
	if failure := metadata.CheckEnv(env); failure != nil {
		return state, failure
	}
	// The batch only reads; it never changes the profile.
	if _, err = p.Batch(ctx, key, func(m *vault.Mutation) error {
		return state.read(p, m, env)
	}); err == nil {
		state.Links, err = openLinks(ctx, raw, master, vaultID, p.ID)
	}
	if err != nil {
		return SyncState{}, VaultError(ctx, err)
	}
	return state, nil
}

// UpdateSync saves changed values of env and changed links in one commit. When
// another command changes either after the read, change runs again with the
// new state, so it must decide from its argument alone.
func (s ModernStore) UpdateSync(ctx context.Context, env string, change func(*SyncState, *Editor) *protocol.Error) (bool, *protocol.Error) {
	return s.updateSync(ctx, env, false, change)
}

// DiscardLinks removes a links file that cannot be read, and with it the links
// of every environment. It keeps a readable file and all values.
func (s ModernStore) DiscardLinks(ctx context.Context) (bool, *protocol.Error) {
	return s.updateSync(ctx, "", true, func(*SyncState, *Editor) *protocol.Error { return nil })
}

func (s ModernStore) updateSync(ctx context.Context, env string, discard bool, change func(*SyncState, *Editor) *protocol.Error) (bool, *protocol.Error) {
	if !project.ValidProfile(s.Profile) {
		return false, protocol.NewError("invalid_argument", "Invalid profile identifier.", 2, nil)
	}
	release, failure := s.lockWriter(ctx)
	if failure != nil {
		return false, failure
	}
	defer release()
	for attempt := 0; ; attempt++ {
		retry := false
		changed, failure := s.updateOnce(ctx, func(editor *Editor) (bool, *protocol.Error) {
			state, err := s.loadSync(ctx, editor, env, discard)
			if err != nil {
				return false, VaultError(ctx, err)
			}
			if failure := editor.state.CheckEnv(env); failure != nil {
				return false, failure
			}
			if failure := change(&state, editor); failure != nil {
				return false, failure
			}
			editor.links.after = state.Links
			return true, nil
		}, nil, &retry)
		if !retry || attempt >= 2 {
			return changed, failure
		}
		s.beforeCommit = nil
	}
}

func (s ModernStore) loadSync(ctx context.Context, editor *Editor, env string, discard bool) (SyncState, error) {
	var state SyncState
	if editor.master == nil {
		return state, vault.ErrKeyMissing
	}
	release, err := maintenance.AcquireShared(ctx, s.root())
	if err != nil {
		return state, err
	}
	editor.links.original, err = s.readLinksHeld(editor.source.ID)
	release()
	if err != nil {
		return state, err
	}
	// Two separate copies: the caller edits one of them.
	editor.links.before, err = openLinks(ctx, editor.links.original, editor.master, editor.vaultID, editor.source.ID)
	if discard && errors.Is(err, errLinksUnreadable) {
		editor.links.discard, err = true, nil
	} else if err == nil {
		state.Links, err = openLinks(ctx, editor.links.original, editor.master, editor.vaultID, editor.source.ID)
	}
	if err != nil {
		return state, err
	}
	state.Links = state.Links.Without(func(link valuesync.Link) bool { return editor.state.CheckEnv(link.Env) != nil })
	editor.links.loaded = true
	err = state.read(editor.source, editor.mutation, env)
	return state, err
}

// linkFilesHeld returns the links file to commit together with the values. The
// caller holds the exclusive gate. A removed environment loses its links.
func (s ModernStore) linkFilesHeld(ctx context.Context, editor *Editor) (map[string][]byte, error) {
	if !editor.links.loaded && len(editor.removedEnvs) == 0 || editor.master == nil {
		return nil, nil
	}
	id := editor.source.ID
	current, err := s.readLinksHeld(id)
	if err != nil {
		return nil, err
	}
	after := editor.links.after
	if editor.links.loaded {
		if !bytes.Equal(current, editor.links.original) {
			return nil, errLinksChanged
		}
		if !editor.links.changed() {
			return nil, nil
		}
	} else {
		before, err := openLinks(ctx, current, editor.master, editor.vaultID, id)
		if errors.Is(err, errLinksUnreadable) {
			// No link in it can be used, so it must not keep the environment.
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		after = before.Without(func(link valuesync.Link) bool { return editor.removedEnvs[link.Env] })
		if len(after) == len(before) {
			return nil, nil
		}
	}
	files := map[string][]byte{valuesync.LinksPath(id): nil}
	if len(after) > 0 {
		if files[valuesync.LinksPath(id)], err = after.Seal(ctx, editor.master, editor.vaultID, id); err != nil {
			return nil, err
		}
	}
	return files, nil
}

var errLinksChanged = errors.New("links changed")

// dropLinksHeld removes the links of a profile that a restore replaces. The
// restored profile has a new ID and starts without links.
func dropLinksHeld(root, name string, files map[string][]byte) (map[string][]byte, error) {
	store := ModernStore{Directory: filepath.Join(root, "profiles"), Profile: name}
	p, exists, err := store.readPublicHeld()
	if err != nil || !exists {
		// A damaged or older profile is replaced as before; its links, if any,
		// stay unused because nothing else has its ID.
		return files, nil
	}
	raw, err := store.readLinksHeld(p.ID)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		files[valuesync.LinksPath(p.ID)] = nil
	}
	return files, nil
}
