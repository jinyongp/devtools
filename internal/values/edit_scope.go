package values

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"time"

	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/vault"
)

// Explicit allowlist of observable identifiers. Neither a value, a digest of
// its plaintext, nor an authentication tag may enter a public edit token.
type slotIdentity struct {
	ID, Version string
	Expiry      *int64
	Expired     bool
}
type valueIdentity struct {
	ID    string
	Kind  vault.ValueKind
	Slots map[string]slotIdentity
}
type valueScope struct {
	address, identity string
	exists            bool
	values            map[string]valueIdentity
	environments      map[string][]string
	bundles           map[string]vault.Bundle
}

func identity(v any) string { b, _ := json.Marshal(v); return string(b) }

func (s ModernStore) editScope(p *vault.Profile, exists bool, now time.Time) *valueScope {
	address := filepath.Clean(s.Directory)
	if absolute, err := filepath.Abs(address); err == nil {
		address = absolute
	}
	m := &valueScope{address: identity([]string{address, s.Profile}), identity: "absent", exists: exists, values: map[string]valueIdentity{}, environments: map[string][]string{}, bundles: map[string]vault.Bundle{}}
	if !exists {
		return m
	}
	m.identity = identity([]any{p.ID, p.Generation, p.VaultID, p.KeyEpoch, p.Sealed})
	for _, env := range p.Envs {
		m.environments[env] = []string{}
	}
	for _, v := range p.Values {
		entry := valueIdentity{ID: v.ID, Kind: v.Kind, Slots: map[string]slotIdentity{}}
		for _, slot := range v.Slots {
			slotID := slotIdentity{slot.ID, slot.Version, slot.ExpiresAt, slot.ExpiresAt != nil && now.Unix() >= *slot.ExpiresAt}
			entry.Slots[slot.Env] = slotID
			if slot.Env != "" {
				m.environments[slot.Env] = append(m.environments[slot.Env], identity([]any{v.ID, v.Name, v.Kind, slotID}))
			}
		}
		m.values[v.Name] = entry
	}
	for _, b := range p.Bundles {
		m.bundles[b.Name] = b
	}
	return m
}
func (m *valueScope) token(kind string, parts ...string) string {
	return protocol.EditToken(false, 0, "values."+kind, append([]string{m.address, m.identity}, parts...)...)
}
func (m *valueScope) slot(key, env string, inherit bool) string {
	v := m.values[key]
	_, present := m.environments[env]
	own, ok := v.Slots[env]
	source := slotIdentity{}
	if !ok && inherit && env != "" {
		source = v.Slots[""]
	}
	return m.token("slot", key, env, identity([]any{env == "" || present, v.ID, v.Kind, own, source}))
}
func (m *valueScope) environment(env string) string {
	members, present := m.environments[env]
	sort.Strings(members)
	return m.token("environment", env, identity([]any{present, members}))
}
func (m *valueScope) bundle(name string) string {
	b := m.bundles[name]
	ids := append([]string{}, b.ValueIDs...)
	sort.Strings(ids)
	return m.token("bundle", name, b.ID, identity(ids))
}

// InspectTarget binds absence as well as an existing exact or inherited
// layer. It has the same metadata-only authority as Inspect.
func (s ModernStore) InspectTarget(ctx context.Context, env, key, targetEnv, bundle string) (ManagedView, *protocol.Error) {
	if !project.ValidProfile(s.Profile) || key != "" && !keyPattern.MatchString(key) || targetEnv != "" && !project.ValidProfile(targetEnv) || bundle != "" && !vault.ValidBundleName(bundle) ||
		key != "" && (targetEnv != "" || bundle != "") || targetEnv != "" && bundle != "" || env != "" && (targetEnv != "" || bundle != "") {
		return ManagedView{}, protocol.NewError("invalid_argument", "Choose a valid value key and layer, environment name or bundle.", 2, nil)
	}
	p, exists, e := s.inspectionProfile(ctx)
	if e != nil {
		return ManagedView{}, e
	}
	m := s.editScope(p, exists, time.Now())
	if env != "" {
		if _, ok := m.environments[env]; !ok {
			return ManagedView{}, failure("env_not_found", "Select an existing environment.")
		}
	}
	out := ManagedView{Profile: s.Profile, Env: env, Revision: editRevision(s.Profile, p, exists)}
	switch {
	case key != "":
		_, out.TargetExists = m.values[key].Slots[env]
		out.EditToken = m.slot(key, env, true)
	case targetEnv != "":
		_, out.TargetExists = m.environments[targetEnv]
		out.EditToken = m.environment(targetEnv)
	case bundle != "":
		_, out.TargetExists = m.bundles[bundle]
		out.EditToken = m.bundle(bundle)
	}
	return out, nil
}
