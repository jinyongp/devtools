// Package foldersync keeps a local folder and its remote copy equal. It selects
// files without Git, sends only what changed, brings back what a remote command
// changed, and never overwrites a file that also changed here.
//
// Both sides run the same build. They talk over one connection that the caller
// provides; see Local.Prepare and Remote.Serve.
package foldersync

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strings"
	"unicode"
)

// Kind is the type of one entry. Sockets, devices and pipes have none and are
// never sent.
type Kind uint8

const (
	File Kind = iota + 1
	Directory
	Link
)

// Entry describes one path of a folder.
type Entry struct {
	// Path is slash-separated and relative to the folder.
	Path string
	Kind Kind
	// Mode holds the permission bits of files and directories.
	Mode uint16
	Size int64
	// Time is the modification time of a file in nanoseconds.
	Time   int64
	Digest [sha256.Size]byte
	// Target is the text of a symbolic link.
	Target string
}

// sameContent ignores the modification time.
func (e Entry) sameContent(other Entry) bool {
	return e.Kind == other.Kind && e.Mode == other.Mode && e.Digest == other.Digest && e.Target == other.Target
}

func (e Entry) same(other Entry) bool { return e.sameContent(other) && e.Time == other.Time }

// Entries is sorted by path. Its encoding shares path prefixes.
type Entries []Entry

var errEncoding = errors.New("invalid folder entries")

func appendEntry(b []byte, previous string, e Entry) []byte {
	shared := 0
	for shared < len(previous) && shared < len(e.Path) && previous[shared] == e.Path[shared] {
		shared++
	}
	b = binary.AppendUvarint(b, uint64(shared))
	b = appendText(b, e.Path[shared:])
	b = append(b, byte(e.Kind))
	b = binary.AppendUvarint(b, uint64(e.Mode))
	switch e.Kind {
	case File:
		b = binary.AppendUvarint(b, uint64(e.Size))
		b = binary.AppendVarint(b, e.Time)
		b = append(b, e.Digest[:]...)
	case Link:
		b = appendText(b, e.Target)
	}
	return b
}

func appendText(b []byte, text string) []byte {
	return append(binary.AppendUvarint(b, uint64(len(text))), text...)
}

// MarshalBinary lets gob store the entries compactly.
func (list Entries) MarshalBinary() ([]byte, error) {
	b := make([]byte, 0, 64*len(list)+8)
	b = binary.AppendUvarint(b, uint64(len(list)))
	previous := ""
	for _, e := range list {
		b = appendEntry(b, previous, e)
		previous = e.Path
	}
	return b, nil
}

func (list *Entries) UnmarshalBinary(b []byte) error {
	r := reader{b: b}
	count := r.count()
	result := make(Entries, 0, count)
	previous := ""
	for range count {
		e := r.entry(previous)
		if r.failed {
			return errEncoding
		}
		result, previous = append(result, e), e.Path
	}
	if r.failed || len(r.b) != 0 {
		return errEncoding
	}
	*list = result
	return nil
}

// reader decodes the compact form. After a failure every value is zero.
type reader struct {
	b      []byte
	failed bool
}

func (r *reader) uvarint() uint64 {
	value, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.failed, r.b = true, nil
		return 0
	}
	r.b = r.b[n:]
	return value
}

func (r *reader) varint() int64 {
	value, n := binary.Varint(r.b)
	if n <= 0 {
		r.failed, r.b = true, nil
		return 0
	}
	r.b = r.b[n:]
	return value
}

// count is bounded by the bytes that are left, so a damaged value cannot
// reserve memory.
func (r *reader) count() int {
	count := r.uvarint()
	if count > uint64(len(r.b)) {
		r.failed = true
		return 0
	}
	return int(count)
}

func (r *reader) bytes(n int) []byte {
	if n > len(r.b) {
		r.failed, r.b = true, nil
		return make([]byte, n&0xff)
	}
	value := r.b[:n]
	r.b = r.b[n:]
	return value
}

func (r *reader) text() string { return string(r.bytes(r.count())) }

func (r *reader) entry(previous string) Entry {
	shared := r.uvarint()
	if shared > uint64(len(previous)) {
		r.failed = true
		return Entry{}
	}
	e := Entry{Path: previous[:shared] + r.text()}
	kind := r.bytes(1)
	e.Kind, e.Mode = Kind(kind[0]), uint16(r.uvarint())
	switch e.Kind {
	case File:
		e.Size, e.Time = int64(r.uvarint()), r.varint()
		copy(e.Digest[:], r.bytes(len(e.Digest)))
	case Directory:
	case Link:
		e.Target = r.text()
	default:
		r.failed = true
	}
	return e
}

// ValidPath accepts only paths that stay inside the folder and outside Git's
// own directories. The other side is not trusted to send such paths.
func ValidPath(path string) bool {
	for name := range strings.SplitSeq(path, "/") {
		if name == "" || name == "." || name == ".." || isGitDirectory(name) {
			return false
		}
	}
	return !strings.ContainsRune(path, 0)
}

// isGitDirectory also covers the other spellings that file systems without
// case or with ignored characters accept for .git.
func isGitDirectory(name string) bool {
	if len(name) == len(".git") {
		return strings.EqualFold(name, ".git")
	}
	if len(name) < len(".git") || name[0] != '.' && name[0] < 0x80 {
		return false
	}
	visible := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name)
	return strings.EqualFold(visible, ".git")
}

// parent returns the directory of a path, or "" at the top.
func parent(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return ""
}

// paths is a set of paths.
type paths map[string]bool

func pathsOf(lists ...[]string) paths {
	set := paths{}
	for _, list := range lists {
		for _, path := range list {
			set[path] = true
		}
	}
	return set
}

// cover reports whether the path or a directory above it is in the set.
func (set paths) cover(path string) bool {
	if len(set) == 0 {
		return false
	}
	for ; path != ""; path = parent(path) {
		if set[path] {
			return true
		}
	}
	return false
}

// within reports whether path is root or below it. An empty root holds all.
func within(path, root string) bool {
	return root == "" || path == root || len(path) > len(root) && path[len(root)] == '/' && path[:len(root)] == root
}
