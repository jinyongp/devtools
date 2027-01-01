package gitsync

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/foldersync"
)

// change leads from one state to another.
type change struct {
	Head  string
	Moved moved
	// Refs are changed references. An empty value removes one.
	Refs map[string]string
	// Stash and Operation apply when the flag is set.
	NewStash     bool
	Stash        []stashed
	NewOperation bool
	Operation    map[string][]byte
	Index        *indexChange
}

// changeTo finds the difference to a later state. The indexes are those that
// the states name.
func (s state) changeTo(next state, staged, nextStaged *index) change {
	c := change{Refs: map[string]string{}}
	if s.Head != next.Head || s.Moved != next.Moved {
		c.Head, c.Moved = next.Head, next.Moved
	}
	for name, value := range next.Refs {
		if s.Refs[name] != value {
			c.Refs[name] = value
		}
	}
	for name := range s.Refs {
		if _, stays := next.Refs[name]; !stays {
			c.Refs[name] = ""
		}
	}
	if !slices.Equal(s.Stash, next.Stash) {
		c.NewStash, c.Stash = true, next.Stash
	}
	if !sameOperation(s.Operation, next.Operation) {
		c.NewOperation, c.Operation = true, next.Operation
	}
	if s.Index != next.Index {
		difference := staged.changeTo(nextStaged)
		c.Index = &difference
	}
	return c
}

// check rejects names that would lead Git to something else. The other side is
// not trusted to send such names.
func (c change) check(format string) error {
	id := func(text string) bool { return len(text) == 2*idSize(format) && hexadecimal(text) }
	name := func(text string) bool {
		return strings.HasPrefix(text, "refs/") && !strings.ContainsFunc(text, func(r rune) bool { return r <= ' ' || r == 0x7f })
	}
	value := func(text string) bool {
		target, symbol := strings.CutPrefix(text, symbolic)
		return symbol && name(target) || !symbol && id(text)
	}
	line := func(text string) bool { return !strings.ContainsAny(text, "\n\x00") }
	wrong := func(text string) error { return fmt.Errorf("the other side sent an invalid name: %.100q", text) }
	if c.Head != "" && !value(c.Head) || c.Moved.ID != "" && !id(c.Moved.ID) || !line(c.Moved.To) {
		return wrong(c.Head)
	}
	for ref, target := range c.Refs {
		if !name(ref) || target != "" && !value(target) {
			return wrong(ref)
		}
	}
	for _, entry := range c.Stash {
		if !id(entry.ID) || !line(entry.Who) || !line(entry.Message) || strings.Contains(entry.Who, "\t") {
			return wrong(entry.ID)
		}
	}
	if c.Index == nil {
		return nil
	}
	for at := range c.Index.Entries {
		if e := &c.Index.Entries[at]; !foldersync.ValidPath(e.Path) || len(e.ID) != idSize(format) || e.Stage > 3 {
			return wrong(e.Path)
		}
	}
	if _, valid := undone(c.Index.Undo, format); !valid {
		return wrong(string(c.Index.Undo))
	}
	return nil
}

// roots are those of the state after the change that it names.
func (c change) roots() map[string]bool {
	return state{Head: c.Head, Refs: c.Refs, Stash: c.Stash}.roots()
}

func (c change) empty() bool {
	return c.Head == "" && len(c.Refs) == 0 && !c.NewStash && !c.NewOperation && c.Index == nil
}

// with returns the state after a change, with the index that results from it.
func (s state) with(c change, staged *index) (state, *index) {
	next := state{Head: cmp.Or(c.Head, s.Head), Refs: map[string]string{}, Stash: s.Stash, Operation: s.Operation, Index: s.Index}
	maps.Copy(next.Refs, s.Refs)
	for name, value := range c.Refs {
		if value == "" {
			delete(next.Refs, name)
		} else {
			next.Refs[name] = value
		}
	}
	if next.Moved = s.Moved; c.Head != "" {
		next.Moved = c.Moved
	}
	if c.NewStash {
		next.Stash = c.Stash
	}
	if c.NewOperation {
		next.Operation = c.Operation
	}
	if c.Index != nil {
		staged = staged.with(*c.Index)
		next.Index = staged.identity()
	}
	return next, staged
}

// plan is what to change in a repository.
type plan struct {
	refs []update
	// head is set when it moves, and stash when the list becomes another one.
	head     string
	newStash bool
	stash    []stashed
	// operation and index are taken from the other side when set.
	operation, index bool
	// saved are values of the other side that cannot be put in their place.
	saved []update
	// headKept is set when HEAD had to stay although it moved on the other side,
	// and indexKept when the staged files changed on both sides.
	headKept, indexKept bool
}

// merge decides what to take from the other side. base is the state that both
// sides had in common. blocked reports branches that must not move.
func merge(base, here, there state, foldCase bool, blocked func(ref string) bool) plan {
	p := plan{}
	final := maps.Clone(here.Refs)
	names := maps.Clone(here.Refs)
	maps.Copy(names, there.Refs)
	maps.Copy(names, base.Refs)
	spelled := newSpellings(foldCase, slices.Collect(maps.Keys(here.Refs)))
	// A removed reference can make room for another one.
	order := slices.SortedFunc(maps.Keys(names), func(a, b string) int {
		return cmp.Or(cmp.Compare(min(1, len(there.Refs[a])), min(1, len(there.Refs[b]))), strings.Compare(a, b))
	})
	for _, name := range order {
		old, mine, other := base.Refs[name], here.Refs[name], there.Refs[name]
		if mine == other || other == old {
			continue
		}
		if mine == old && !blocked(name) && (mine != "" || spelled.free(name)) {
			p.refs = append(p.refs, update{Name: name, Old: mine, New: other})
			spelled.change(name, other != "")
			if final[name] = other; other == "" {
				delete(final, name)
			}
			continue
		}
		if other != "" && !strings.HasPrefix(other, symbolic) && lasting(name) {
			p.saved = append(p.saved, update{Name: name, Old: mine, New: other})
		}
	}
	if there.Head != here.Head && there.Head != base.Head {
		branch, attached := strings.CutPrefix(there.Head, symbolic)
		// The branch must be the one that the other side has, and not be open in
		// another working tree.
		if here.Head == base.Head && (!attached || !blocked(branch) && final[branch] == there.Refs[branch]) {
			p.head = there.Head
		} else {
			p.headKept = true
			if !attached {
				p.saved = append(p.saved, update{Name: "HEAD", New: there.Head})
			}
		}
	}
	// New entries do not depend on the others, and a removed one is removed here.
	for _, entry := range there.Stash {
		if !slices.Contains(base.Stash, entry) && !slices.Contains(here.Stash, entry) {
			p.stash = append(p.stash, entry)
		}
	}
	for _, entry := range here.Stash {
		if slices.Contains(there.Stash, entry) || !slices.Contains(base.Stash, entry) {
			p.stash = append(p.stash, entry)
		}
	}
	p.newStash = here.torn || !slices.Equal(p.stash, here.Stash)
	p.operation = !sameOperation(there.Operation, here.Operation) && !sameOperation(there.Operation, base.Operation) && between(here.Operation, base.Operation, there.Operation)
	if there.Index != here.Index && there.Index != base.Index {
		p.index = here.Index == base.Index
		p.indexKept = !p.index
	}
	return p
}

// lasting reports whether a reference is more than a note that Git can make
// again.
func lasting(name string) bool {
	for _, prefix := range []string{"refs/remotes/", "refs/bisect/", "refs/rewritten/", "refs/worktree/"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

// between reports whether the files are the old ones, or a mix with the new
// ones that an interrupted exchange left behind.
func between(files, old, next map[string][]byte) bool {
	same := func(other map[string][]byte, name string) bool {
		a, here := files[name]
		b, there := other[name]
		return here == there && bytes.Equal(a, b)
	}
	names := maps.Clone(files)
	if names == nil {
		names = map[string][]byte{}
	}
	maps.Copy(names, old)
	maps.Copy(names, next)
	for name := range names {
		if !same(old, name) && !same(next, name) {
			return false
		}
	}
	return true
}

// spellings finds references whose files would overwrite each other. A branch
// cannot have the name of a directory with branches, and some file systems do
// not tell upper from lower case.
type spellings struct {
	foldCase bool
	// names count the references at and below every part of a name.
	names map[string]map[string]int
	leafs map[string]bool
}

func newSpellings(foldCase bool, names []string) *spellings {
	s := &spellings{foldCase: foldCase, names: map[string]map[string]int{}, leafs: map[string]bool{}}
	for _, name := range names {
		s.change(name, true)
	}
	return s
}

func (s *spellings) fold(name string) string {
	if s.foldCase {
		return strings.ToLower(name)
	}
	return name
}

func (s *spellings) change(name string, exists bool) {
	s.leafs[s.fold(name)] = exists
	for i := range len(name) + 1 {
		if i < len(name) && name[i] != '/' {
			continue
		}
		folded := s.fold(name[:i])
		if s.names[folded] == nil {
			s.names[folded] = map[string]int{}
		}
		if exists {
			s.names[folded][name[:i]]++
		} else if s.names[folded][name[:i]]--; s.names[folded][name[:i]] <= 0 {
			delete(s.names[folded], name[:i])
		}
	}
}

// free reports whether a new reference can have the name.
func (s *spellings) free(name string) bool {
	if len(s.names[s.fold(name)]) > 0 {
		return false
	}
	for i := range name {
		if name[i] != '/' {
			continue
		}
		folded := s.fold(name[:i])
		if s.leafs[folded] {
			return false
		}
		for spelled := range s.names[folded] {
			if spelled != name[:i] {
				return false
			}
		}
	}
	return true
}
