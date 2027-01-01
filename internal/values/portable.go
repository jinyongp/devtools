package values

import (
	"maps"
	"slices"
	"time"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/vault"
)

// Portable is a snapshot on its way to another devtools process. It has no
// launch ticket, because that counts only where the vault is.
type Portable struct {
	Profile, Selection string
	Inject             bool
	Envs               []string
	Entries            []PortableEntry
	Prerequisites      map[string]Prerequisite
	// Expiry is in seconds since 1970, 0 when no value expires.
	Expiry int64
}

// PortableEntry is one value.
type PortableEntry struct {
	Kind             Kind
	Name, Env, Value string
}

// Portable copies the values out of a snapshot.
func (s *Snapshot) Portable() Portable {
	p := Portable{Profile: s.state.Profile, Selection: s.metadata.Selection, Inject: s.canInject, Prerequisites: s.state.Prerequisites()}
	for env, exists := range s.state.Envs {
		if exists {
			p.Envs = append(p.Envs, env)
		}
	}
	slices.Sort(p.Envs)
	for _, name := range slices.Sorted(maps.Keys(s.state.Keys)) {
		e := s.state.Keys[name]
		if e.Common != nil {
			p.Entries = append(p.Entries, PortableEntry{Kind: e.Kind, Name: name, Value: *e.Common})
		}
		for _, env := range slices.Sorted(maps.Keys(e.Envs)) {
			p.Entries = append(p.Entries, PortableEntry{Kind: e.Kind, Name: name, Env: env, Value: e.Envs[env]})
		}
	}
	if s.metadata.EarliestExpiry != nil {
		p.Expiry = s.metadata.EarliestExpiry.Unix()
	}
	return p
}

// Snapshot returns the values as a snapshot again.
func (p Portable) Snapshot() (*Snapshot, *protocol.Error) {
	id, err := vault.NewID()
	if err != nil {
		return nil, storageError()
	}
	s := &Snapshot{state: newState(p.Profile), canInject: p.Inject, metadata: SnapshotMetadata{Selection: p.Selection, Identity: vault.InputIdentity{Revision: id}, Slots: []vault.SlotReference{}}}
	s.state.prerequisites = maps.Clone(p.Prerequisites)
	for _, env := range p.Envs {
		s.state.Envs[env] = true
	}
	for _, e := range p.Entries {
		if _, failure := s.state.Set(e.Kind, e.Name, e.Env, e.Value); failure != nil {
			s.Destroy()
			return nil, failure
		}
	}
	if p.Expiry != 0 {
		expiry := time.Unix(p.Expiry, 0)
		s.metadata.EarliestExpiry = &expiry
	}
	return s, nil
}
