package foldersync

import (
	"cmp"
	"slices"
	"strings"
)

// plan is what makes both sides equal to final.
type plan struct {
	final Entries
	// toLocal and toRemote are the entries to write on each side.
	toLocal, toRemote []changeEntry
	// removeLocal and removeRemote list children after their directory.
	removeLocal, removeRemote []string
	kept                      []conflict
}

type changeEntry struct {
	Entry Entry
	// Content is set when the receiving side does not have the file's content.
	Content bool
}

// conflict is a path that changed on both sides. The local one stays.
type conflict struct {
	remote Entry
	// deleted is set when the remote side deleted the path.
	deleted bool
}

// merge decides every path from the entries both sides had in common, the base.
// A side that differs from the base changed the path. All lists are sorted.
func merge(base, local, remote Entries) plan {
	var p plan
	structural := false
	walk(base, local, remote, func(b, l, r *Entry) {
		if (l == nil) != (r == nil) || l != nil && l.Kind != r.Kind {
			structural = true
		}
		final, conflicted := decide(b, l, r)
		if final != nil {
			p.final = append(p.final, *final)
		}
		if conflicted {
			c := conflict{deleted: r == nil}
			if r == nil {
				c.remote = Entry{Path: l.Path}
			} else {
				c.remote = *r
			}
			// Two different permissions of one directory leave nothing to keep.
			if r == nil || l == nil || l.Kind != Directory || r.Kind != Directory {
				p.kept = append(p.kept, c)
			}
		}
	})
	if structural {
		p.connect(local, remote)
	}
	walk(p.final, local, remote, func(f, l, r *Entry) {
		switch {
		case f == nil:
			if l != nil {
				p.removeLocal = append(p.removeLocal, l.Path)
			}
			if r != nil {
				p.removeRemote = append(p.removeRemote, r.Path)
			}
		default:
			if l == nil || !l.same(*f) {
				p.toLocal = append(p.toLocal, changeEntry{Entry: *f, Content: needsContent(l, f)})
			}
			if r == nil || !r.same(*f) {
				p.toRemote = append(p.toRemote, changeEntry{Entry: *f, Content: needsContent(r, f)})
			}
		}
	})
	return p
}

func needsContent(have, want *Entry) bool {
	return want.Kind == File && (have == nil || have.Kind != File || have.Digest != want.Digest)
}

// decide returns the entry both sides will have, nil for none.
func decide(b, l, r *Entry) (final *Entry, conflicted bool) {
	switch {
	case l == nil && r == nil:
		return nil, false
	case l == nil:
		// Deleted here or no longer sent.
		if b == nil {
			return r, false
		}
		return nil, !b.sameContent(*r)
	case r == nil:
		if b == nil {
			return l, false
		}
		if b.sameContent(*l) {
			return nil, false
		}
		return l, true
	case l.sameContent(*r):
		// Only the time can differ. A new time here wins over one there.
		if b != nil && b.sameContent(*l) && b.Time == l.Time {
			return r, false
		}
		return l, false
	case b != nil && b.sameContent(*l):
		return r, false
	case b != nil && b.sameContent(*r):
		return l, false
	}
	return l, true
}

// connect makes sure that every final path is below final directories.
func (p *plan) connect(local, remote Entries) {
	final := make(map[string]Entry, len(p.final))
	for _, e := range p.final {
		final[e.Path] = e
	}
	var ensure func(path string) bool
	ensure = func(path string) bool {
		if path == "" {
			return true
		}
		e, exists := final[path]
		if exists && e.Kind == Directory {
			return true
		}
		directory, here := find(local, path)
		if !here {
			directory, _ = find(remote, path)
		}
		// Anything else here keeps its place, and the remote content is kept aside.
		if directory.Kind != Directory || !ensure(parent(path)) {
			return false
		}
		if exists {
			// The remote side replaced a directory that got new content here.
			p.kept = append(p.kept, conflict{remote: e})
		}
		final[path] = directory
		return true
	}
	for _, e := range p.final {
		if _, still := final[e.Path]; !still {
			continue
		}
		if !ensure(parent(e.Path)) {
			// A file here took the place of the remote directory.
			delete(final, e.Path)
			if e.Kind != Directory {
				p.kept = append(p.kept, conflict{remote: e})
			}
		}
	}
	p.final = p.final[:0]
	for _, e := range final {
		p.final = append(p.final, e)
	}
	slices.SortFunc(p.final, byPath)
	slices.SortFunc(p.kept, func(a, b conflict) int { return byPath(a.remote, b.remote) })
}

func byPath(a, b Entry) int { return strings.Compare(a.Path, b.Path) }

func find(list Entries, path string) (Entry, bool) {
	i, found := slices.BinarySearchFunc(list, path, func(e Entry, path string) int { return strings.Compare(e.Path, path) })
	if !found {
		return Entry{}, false
	}
	return list[i], true
}

// walk visits the union of three sorted lists with nil for an absent entry.
func walk(a, b, c Entries, visit func(a, b, c *Entry)) {
	for len(a) > 0 || len(b) > 0 || len(c) > 0 {
		first := ""
		for _, list := range [...]Entries{a, b, c} {
			if len(list) > 0 && (first == "" || cmp.Less(list[0].Path, first)) {
				first = list[0].Path
			}
		}
		take := func(list *Entries) *Entry {
			if len(*list) == 0 || (*list)[0].Path != first {
				return nil
			}
			e := &(*list)[0]
			*list = (*list)[1:]
			return e
		}
		visit(take(&a), take(&b), take(&c))
	}
}

// difference returns the entries of now that differ from base and the paths
// that base has and now lacks.
func difference(base, now Entries) (changed Entries, removed []string) {
	walk(base, now, nil, func(b, n, _ *Entry) {
		switch {
		case n == nil:
			removed = append(removed, b.Path)
		case b == nil || !b.same(*n):
			changed = append(changed, *n)
		}
	})
	return changed, removed
}

// patched is the inverse of difference.
func patched(base, changed Entries, removed []string) Entries {
	result := make(Entries, 0, len(base)+len(changed))
	gone := make(map[string]bool, len(removed))
	for _, path := range removed {
		gone[path] = true
	}
	walk(base, changed, nil, func(b, c, _ *Entry) {
		switch {
		case c != nil:
			result = append(result, *c)
		case !gone[b.Path]:
			result = append(result, *b)
		}
	})
	return result
}
