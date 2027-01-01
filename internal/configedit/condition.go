package configedit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/jinyongp/devtools/internal/projectfile"
	"github.com/jinyongp/devtools/internal/protocol"
)

type declaration [2]string
type configScope struct {
	raw         map[string]any
	refs, users map[declaration][]declaration
}

var groups = []string{"tools", "presets", "commands", "ports", "proxies"}

func resource(op Operation) declaration {
	kind, _, _ := strings.Cut(op.Op, ".")
	if kind == "project" {
		return declaration{}
	}
	if kind == "proxy" {
		return declaration{"proxies", op.Name}
	}
	return declaration{kind + "s", op.Name}
}
func table(raw map[string]any, group string) map[string]any {
	t, _ := raw[group].(map[string]any)
	return t
}
func newScope(raw map[string]any) *configScope {
	s := &configScope{raw: raw, refs: map[declaration][]declaration{}, users: map[declaration][]declaration{}}
	add := func(from, to declaration) {
		s.refs[from] = append(s.refs[from], to)
		s.users[to] = append(s.users[to], from)
	}
	for _, group := range groups {
		for _, name := range keys(table(raw, group)) {
			id := declaration{group, name}
			v := table(table(raw, group), name)
			sources := []map[string]any{v}
			if group == "commands" && v["compose"] == nil {
				sources = append(sources, table(raw, "defaults"))
			}
			for _, source := range sources {
				for _, f := range [][2]string{{"requires", "presets"}, {"tools", "tools"}, {"serve", "ports"}} {
					entries, _ := source[f[0]].([]any)
					for _, x := range entries {
						if ref, ok := x.(string); ok {
							add(id, declaration{f[1], ref})
						}
					}
				}
			}
			if group == "proxies" {
				if port, ok := v["port"].(string); ok {
					add(id, declaration{"ports", port})
				}
			}
		}
	}
	return s
}

func (s *configScope) value(id declaration) any {
	if id[0] == "" {
		result := map[string]any{}
		for k, v := range s.raw {
			result[k] = v
		}
		for _, group := range groups {
			delete(result, group)
		}
		return result
	}
	return table(s.raw, id[0])[id[1]]
}

func (s *configScope) dependencies(id declaration) map[string]any {
	result := map[string]any{}
	seen := map[declaration]bool{}
	var visit func(declaration)
	visit = func(x declaration) {
		if seen[x] {
			return
		}
		seen[x] = true
		for _, dep := range s.refs[x] {
			result[dep[0]+"/"+dep[1]] = s.value(dep)
			visit(dep)
		}
	}
	visit(id)
	if id[0] == "commands" {
		for _, k := range []string{"bundle", "profile", "env_files", "remote"} {
			result[k] = s.raw[k]
		}
		if table(table(s.raw, "commands"), id[1])["compose"] != nil {
			result["compose"] = s.raw["compose"]
			result["ingress"] = s.raw["ingress"]
		} else {
			result["defaults"] = s.raw["defaults"]
		}
	}
	result["users"] = s.users[id]
	return result
}

func selectedFields(raw, patch map[string]any, whole bool) any {
	result := map[string]any{}
	for k, v := range patch {
		previous, exists := raw[k]
		if obj, ok := v.(map[string]any); ok && !whole {
			nested, valid := previous.(map[string]any)
			if valid || !exists {
				result[k] = selectedFields(nested, obj, k == "tool_overrides")
				continue
			}
		}
		result[k] = []any{exists, previous}
	}
	return result
}

func (s *configScope) declaration(id declaration) any {
	return []any{id, s.value(id), s.dependencies(id)}
}

func (s *configScope) review(next *configScope, ops []Operation, impact Impact) any {
	facts := []any{ops, impact.Commands}
	for _, op := range ops {
		id := resource(op)
		before := s.value(id)
		if raw, ok := before.(map[string]any); ok && strings.HasSuffix(op.Op, ".update") {
			before = selectedFields(raw, op.Value, false)
		}
		facts = append(facts, []any{id, before, s.dependencies(id), next.dependencies(id)})
		if op.NewName != "" {
			facts = append(facts, s.declaration(declaration{id[0], op.NewName}))
		}
	}
	return facts
}

// Both file stamps are bound to the comparison. Equal content with a new
// file identity requires review. Changed content may preserve the selected
// declarations, in which case we edit the newer document with its own CAS.
type fileCondition struct{ path, content, revision string }

func fileScope(s *projectfile.Snapshot) fileCondition {
	digest := sha256.Sum256(s.Bytes)
	return fileCondition{lockKey(s.Path), hex.EncodeToString(digest[:8]), s.Revision[:16]}
}
func (f fileCondition) token(preview bool, facts any) string {
	raw, _ := json.Marshal(facts)
	token := protocol.EditToken(preview, 0, "config", f.path, f.content, f.revision, string(raw))
	return token[:len(token)-32] + f.content + f.revision
}
func (f fileCondition) matches(c protocol.EditCondition, facts any) bool {
	if c.Position != 0 || len(c.Match) < 64 {
		return false
	}
	stamps := c.Match[len(c.Match)-32:]
	if stamps[:16] == f.content && stamps[16:] != f.revision {
		return false
	}
	f.content, f.revision = stamps[:16], stamps[16:]
	return c.Match == f.token(c.Preview, facts)
}
func (s *configScope) tokens(file fileCondition) map[string]map[string]string {
	result := map[string]map[string]string{"project": {"": file.token(false, s.declaration(declaration{}))}}
	for _, group := range groups {
		result[group] = map[string]string{}
		for name := range table(s.raw, group) {
			result[group][name] = file.token(false, s.declaration(declaration{group, name}))
		}
	}
	return result
}
