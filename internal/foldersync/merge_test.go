package foldersync

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// tree builds sorted entries from "path=content" and "path/" words.
func tree(words string) Entries {
	list := Entries{}
	for word := range strings.FieldsSeq(words) {
		path, content, file := strings.Cut(word, "=")
		e := Entry{Path: strings.TrimSuffix(path, "/"), Kind: Directory, Mode: 0755}
		if file {
			content, at, _ := strings.Cut(content, "@")
			e.Kind, e.Mode, e.Size = File, 0644, int64(len(content))
			copy(e.Digest[:], content)
			fmt.Sscan(at, &e.Time)
		}
		list = append(list, e)
	}
	slices.SortFunc(list, byPath)
	return list
}

func words(list Entries) string {
	result := []string{}
	for _, e := range list {
		if e.Kind == Directory {
			result = append(result, e.Path+"/")
			continue
		}
		word := e.Path + "=" + strings.TrimRight(string(e.Digest[:]), "\x00")
		if e.Time != 0 {
			word += fmt.Sprintf("@%d", e.Time)
		}
		result = append(result, word)
	}
	return strings.Join(result, " ")
}

func TestMergeDecisions(t *testing.T) {
	for _, test := range []struct{ name, base, local, remote, final, kept string }{
		{"nothing changed", "a=1", "a=1", "a=1", "a=1", ""},
		{"first time", "", "a=1 d/ d/b=2", "", "a=1 d/ d/b=2", ""},
		{"changed there", "a=1", "a=1", "a=2", "a=2", ""},
		{"changed here", "a=1", "a=2", "a=1", "a=2", ""},
		{"changed the same way", "a=1", "a=2", "a=2", "a=2", ""},
		{"changed on both sides", "a=1", "a=2", "a=3", "a=2", "a=3"},
		{"deleted there", "a=1 b=1", "a=1 b=1", "b=1", "b=1", ""},
		{"deleted here", "a=1 b=1", "b=1", "a=1 b=1", "b=1", ""},
		{"deleted on both sides", "a=1", "", "", "", ""},
		{"deleted there but changed here", "a=1", "a=2", "", "a=2", "a deleted"},
		{"deleted here but changed there", "a=1", "", "a=2", "", "a=2"},
		{"created there", "", "", "d/ d/a=1", "d/ d/a=1", ""},
		{"created differently on both sides", "", "a=1", "a=2", "a=1", "a=2"},
		{"lost base", "", "a=1 b=1", "a=1 b=2", "a=1 b=1", "b=2"},
		{"touched there", "a=1@5", "a=1@5", "a=1@9", "a=1@9", ""},
		{"touched here", "a=1@5", "a=1@7", "a=1@5", "a=1@7", ""},
		{"touched here and changed there", "a=1@5", "a=1@7", "a=2@9", "a=2@9", ""},
		{"changed here and touched there", "a=1@5", "a=2@7", "a=1@9", "a=2@7", ""},
		{"touched on both sides", "a=1@5", "a=1@7", "a=1@9", "a=1@7", ""},
		{"new file here in a directory deleted there", "d/ d/a=1", "d/ d/a=1 d/b=1", "", "d/ d/b=1", ""},
		{"new file there in a directory deleted here", "d/ d/a=1", "", "d/ d/a=1 d/b=1", "d/ d/b=1", ""},
		{"directory became a file there", "d/ d/a=1", "d/ d/a=1", "d=1", "d=1", ""},
		{"directory became a file there but got a file here", "d/ d/a=1", "d/ d/a=1 d/b=1", "d=1", "d/ d/b=1", "d=1"},
		{"directory became a file here but got a file there", "d/ d/a=1", "d=1", "d/ d/a=1 d/b=1", "d=1", "d/b=1"},
		{"nested new directories there", "a=1", "a=1", "a=1 x/ x/y/ x/y/z=1", "a=1 x/ x/y/ x/y/z=1", ""},
	} {
		p := merge(tree(test.base), tree(test.local), tree(test.remote))
		kept := []string{}
		for _, c := range p.kept {
			if c.deleted {
				kept = append(kept, c.remote.Path+" deleted")
			} else {
				kept = append(kept, words(Entries{c.remote}))
			}
		}
		if got := words(p.final); got != test.final || strings.Join(kept, " ") != test.kept {
			t.Errorf("%s: final %q, kept %q; want %q and %q", test.name, got, kept, test.final, test.kept)
		}
		checkPlan(t, test.name, p, tree(test.local), tree(test.remote))
	}
}

// checkPlan applies the plan to both lists and checks what must always hold.
func checkPlan(t *testing.T, name string, p plan, local, remote Entries) {
	t.Helper()
	apply := func(list Entries, write []changeEntry, remove []string) string {
		changed := Entries{}
		for _, c := range write {
			have, exists := find(list, c.Entry.Path)
			if want := c.Entry.Kind == File && (!exists || have.Kind != File || have.Digest != c.Entry.Digest); want != c.Content {
				t.Errorf("%s: wrong content request for %s", name, c.Entry.Path)
			}
			changed = append(changed, c.Entry)
		}
		return words(patched(list, changed, remove))
	}
	final := words(p.final)
	if got := apply(local, p.toLocal, p.removeLocal); got != final {
		t.Errorf("%s: this side ends with %q instead of %q", name, got, final)
	}
	if got := apply(remote, p.toRemote, p.removeRemote); got != final {
		t.Errorf("%s: the remote side ends with %q instead of %q", name, got, final)
	}
	for _, e := range p.final {
		if up := parent(e.Path); up != "" {
			if directory, found := find(p.final, up); !found || directory.Kind != Directory {
				t.Errorf("%s: %s has no directory in %q", name, e.Path, final)
			}
		}
	}
}

// TestMergeNeverLosesAChange builds random trees and checks that every version
// made by either side is in the result or kept.
func TestMergeNeverLosesAChange(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	paths := []string{"a", "b", "a/a", "a/b", "b/a", "a/a/a", "a/a/b", "b/a/a"}
	version := 0
	change := func(list Entries, edits int) Entries {
		for range edits {
			path := paths[random.IntN(len(paths))]
			if random.IntN(3) == 0 {
				list = slices.DeleteFunc(slices.Clone(list), func(e Entry) bool { return within(e.Path, path) })
				continue
			}
			version++
			next := Entries{}
			for _, e := range list {
				if !within(e.Path, path) {
					next = append(next, e)
				}
			}
			usable := true
			for up := parent(path); up != ""; up = parent(up) {
				if e, found := find(next, up); found && e.Kind != Directory {
					usable = false
				} else if !found {
					next = append(next, tree(up+"/")...)
					slices.SortFunc(next, byPath)
				}
			}
			if !usable {
				continue
			}
			next = append(next, tree(fmt.Sprintf("%s=v%d", path, version))...)
			slices.SortFunc(next, byPath)
			list = next
		}
		return list
	}
	for round := range 20000 {
		base := change(nil, 1+random.IntN(6))
		local, remote := change(base, random.IntN(4)), change(base, random.IntN(4))
		name := fmt.Sprintf("round %d: base %q local %q remote %q", round, words(base), words(local), words(remote))
		p := merge(base, local, remote)
		checkPlan(t, name, p, local, remote)
		for side, list := range map[string]Entries{"local": local, "remote": remote} {
			for _, e := range list {
				if old, found := find(base, e.Path); e.Kind != File || found && old.sameContent(e) {
					continue
				}
				if final, found := find(p.final, e.Path); found && final.sameContent(e) {
					continue
				}
				if side == "remote" && slices.ContainsFunc(p.kept, func(c conflict) bool { return c.remote.sameContent(e) && c.remote.Path == e.Path }) {
					continue
				}
				t.Errorf("%s: the %s version of %s is lost", name, side, e.Path)
			}
		}
		if t.Failed() {
			return
		}
	}
}

func TestEntriesEncoding(t *testing.T) {
	list := tree("a=1@-5 a/=x b/ b/c=2@1893456000000000000 b/cd=3")
	list = append(list, Entry{Path: "link", Kind: Link, Target: "../somewhere"})
	data, err := list.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var got Entries
	if err := got.UnmarshalBinary(data); err != nil || !slices.Equal(got, list) {
		t.Fatalf("%+v %v", got, err)
	}
	for cut := range data {
		if err := got.UnmarshalBinary(data[:cut]); err == nil {
			t.Fatalf("accepted %d of %d bytes", cut, len(data))
		}
	}
}

func TestValidPath(t *testing.T) {
	for path, want := range map[string]bool{
		"a": true, "a/b.txt": true, ".gitignore": true, ".github/x": true, "한글/파일": true, "a b": true, "..a": true,
		"": false, ".": false, "..": false, "../a": false, "a/../b": false, "/a": false, "a//b": false, "a/": false, "a\x00b": false,
		".git": false, ".git/config": false, "a/.GIT/hooks/x": false, ".g\u200cit/config": false,
	} {
		if ValidPath(path) != want {
			t.Errorf("ValidPath(%q) is %v", path, !want)
		}
	}
}
