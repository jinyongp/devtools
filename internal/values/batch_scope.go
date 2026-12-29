package values

import (
	"sort"

	"github.com/jinyongp/devtools/internal/protocol"
)

func (c Change) preview() bool {
	return c.Bundle != nil && c.Bundle.Preview || c.Import != nil && c.Import.Preview
}

// Public import conditions cover selection and policy only. Actual content
// equality is checked exclusively by the protected receipt fingerprint.
func (m *valueScope) batchToken(c Change) string {
	parts := []string{m.address, m.identity, c.Action, c.Env}
	switch {
	case c.Bundle != nil:
		b := c.Bundle
		members := append([]string{}, b.Members...)
		sort.Strings(members)
		parts = append(parts, m.bundle(b.Name), m.bundle(b.NewName))
		for _, name := range members {
			v := m.values[name]
			parts = append(parts, name, v.ID, string(v.Kind))
		}
	case c.Import != nil:
		b := c.Import
		input, e := ParseDotenv(b.Content)
		if e != nil {
			return ""
		}
		keys := make([]string, 0, len(input))
		for key := range input {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		variables := append([]string{}, b.Variables...)
		sort.Strings(variables)
		parts = append(parts, m.bundle(b.Bundle), identity(variables), identity([]bool{b.LayerOnly, b.Overwrite}))
		for _, key := range keys {
			parts = append(parts, m.slot(key, c.Env, !b.LayerOnly))
		}
	default:
		return ""
	}
	return protocol.EditToken(true, 0, "values.batch", parts...)
}

func (m *valueScope) matchesBatch(c Change) bool {
	// The Dashboard first previews with all new keys secret. Reclassifying
	// them may request another preview against that same observation. Only
	// the resulting token can publish the selected public keys.
	if c.Import != nil && c.Import.Preview && !c.Import.LayerOnly && len(c.Import.Variables) > 0 {
		initial := *c.Import
		initial.Variables = nil
		before := c
		before.Import = &initial
		if m.matchesBatch(before) {
			return true
		}
	}
	if c.Bundle != nil && c.IfMatch == m.bundle(c.Bundle.Name) {
		return true
	}
	if c.IfMatch == m.batchToken(c) {
		return true
	}
	if !m.exists || c.Env != "" {
		return false
	}
	// Two independent imports can both observe an uncreated profile.
	absent := &valueScope{address: m.address, identity: "absent"}
	if c.Import != nil {
		input, e := ParseDotenv(c.Import.Content)
		return e == nil && m.bundles[c.Import.Bundle].ID == "" && absent.sameSelection(m, c, input) && c.IfMatch == absent.batchToken(c)
	}
	return c.Bundle != nil && c.Action == "bundle.set" && m.bundles[c.Bundle.Name].ID == "" &&
		(c.IfMatch == absent.bundle(c.Bundle.Name) || len(c.Bundle.Members) == 0 && c.IfMatch == absent.batchToken(c))
}
