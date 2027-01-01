package gitsync

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"slices"
	"strconv"
	"strings"
)

// index is Git's list of staged files. Reading and writing it here keeps what
// Git remembers about unchanged files, so a large repository is not read again
// after its state was sent.
type index struct {
	entries []indexEntry
	// undo is the extension with the sides of resolved conflicts.
	undo []byte
}

type indexEntry struct {
	Path  string
	Stage uint8
	Mode  uint32
	// ID is the binary object name.
	ID string
	// Flags are those of Git that have a meaning beyond one computer.
	Flags uint8
	stat  fileStat
	// unsure entries can belong to a file that changed right after Git saw it.
	unsure bool
}

const (
	flagAssumeValid uint8 = 1 << iota
	flagSkipWorktree
	flagIntentToAdd
)

const modeGitlink = 0160000

// fileStat is what Git remembers about a file to see that it did not change.
type fileStat struct {
	ctime, ctimeNanos, mtime, mtimeNanos uint32
	device, node, user, group, size      uint32
}

var (
	errIndex = errors.New("the index of the repository is damaged")
	// errIndexForm reports a form of the index that only Git reads.
	errIndexForm = errors.New("the index has an extension that is not supported")
)

func newHash(format string) hash.Hash {
	if format == "sha256" {
		return sha256.New()
	}
	return sha1.New()
}

func idSize(format string) int { return newHash(format).Size() }

// parseIndex reads versions 2 to 4.
func parseIndex(data []byte, format string) (*index, error) {
	size := idSize(format)
	if len(data) < 12+size || string(data[:4]) != "DIRC" {
		return nil, errIndex
	}
	version, count := binary.BigEndian.Uint32(data[4:]), binary.BigEndian.Uint32(data[8:])
	if version < 2 || version > 4 {
		return nil, errIndexForm
	}
	body, sum := data[:len(data)-size], data[len(data)-size:]
	// Git can be told to leave the checksum out.
	if check := newHash(format); !bytes.Equal(sum, make([]byte, size)) {
		check.Write(body)
		if !bytes.Equal(check.Sum(nil), sum) {
			return nil, errIndex
		}
	}
	result := &index{entries: make([]indexEntry, 0, min(int(count), len(body)/(42+size)+1))}
	rest, previous := body[12:], ""
	for range count {
		fixed := 40 + size + 2
		if len(rest) < fixed {
			return nil, errIndex
		}
		field := func(i int) uint32 { return binary.BigEndian.Uint32(rest[4*i:]) }
		e := indexEntry{
			stat: fileStat{ctime: field(0), ctimeNanos: field(1), mtime: field(2), mtimeNanos: field(3), device: field(4), node: field(5), user: field(7), group: field(8), size: field(9)},
			Mode: field(6), ID: string(rest[40 : 40+size]),
		}
		flags := binary.BigEndian.Uint16(rest[40+size:])
		e.Stage = uint8(flags >> 12 & 3)
		if flags&0x8000 != 0 {
			e.Flags |= flagAssumeValid
		}
		if flags&0x4000 != 0 {
			if version < 3 || len(rest) < fixed+2 {
				return nil, errIndex
			}
			extended := binary.BigEndian.Uint16(rest[fixed:])
			if extended&0x4000 != 0 {
				e.Flags |= flagSkipWorktree
			}
			if extended&0x2000 != 0 {
				e.Flags |= flagIntentToAdd
			}
			fixed += 2
		}
		if version == 4 {
			strip, used := offsetVarint(rest[fixed:])
			if used == 0 || strip > uint64(len(previous)) {
				return nil, errIndex
			}
			rest = rest[fixed+used:]
			end := bytes.IndexByte(rest, 0)
			if end < 0 {
				return nil, errIndex
			}
			e.Path = previous[:len(previous)-int(strip)] + string(rest[:end])
			rest = rest[end+1:]
		} else {
			end := bytes.IndexByte(rest[fixed:], 0)
			if end < 0 {
				return nil, errIndex
			}
			e.Path = string(rest[fixed : fixed+end])
			// One to eight NUL bytes align the next entry.
			length := (fixed + end + 8) &^ 7
			if length > len(rest) {
				return nil, errIndex
			}
			rest = rest[length:]
		}
		previous = e.Path
		result.entries = append(result.entries, e)
	}
	for len(rest) > 0 {
		if len(rest) < 8 {
			return nil, errIndex
		}
		name, length := string(rest[:4]), uint64(binary.BigEndian.Uint32(rest[4:]))
		if length > uint64(len(rest)-8) {
			return nil, errIndex
		}
		switch {
		case name == "REUC":
			result.undo = bytes.Clone(rest[8 : 8+length])
		case name[0] < 'A' || name[0] > 'Z':
			// A split index or directories without their files.
			return nil, errIndexForm
		}
		rest = rest[8+length:]
	}
	if !slices.IsSortedFunc(result.entries, compareEntries) {
		return nil, errIndex
	}
	return result, nil
}

// undone returns the objects that the data about resolved conflicts names, and
// whether Git can read it.
func undone(data []byte, format string) (ids []string, valid bool) {
	for len(data) > 0 {
		// A path and the modes of the three sides, each with a NUL byte.
		fields := bytes.SplitN(data, []byte{0}, 5)
		if len(fields) < 5 || len(fields[0]) == 0 {
			return nil, false
		}
		data = fields[4]
		for _, text := range fields[1:4] {
			mode, err := strconv.ParseUint(string(text), 8, 32)
			if err != nil {
				return nil, false
			}
			if mode == 0 {
				continue
			}
			if len(data) < idSize(format) {
				return nil, false
			}
			if mode != modeGitlink {
				ids = append(ids, hex.EncodeToString(data[:idSize(format)]))
			}
			data = data[idSize(format):]
		}
	}
	return ids, true
}

func compareEntries(a, b indexEntry) int {
	if order := strings.Compare(a.Path, b.Path); order != 0 {
		return order
	}
	return int(a.Stage) - int(b.Stage)
}

// offsetVarint reads the number format of version 4.
func offsetVarint(b []byte) (value uint64, used int) {
	for used < len(b) && used < 9 {
		c := b[used]
		used++
		value |= uint64(c & 0x7f)
		if c&0x80 == 0 {
			return value, used
		}
		value = (value + 1) << 7
	}
	return 0, 0
}

// encode writes the oldest version that can hold the entries.
func (x *index) encode(format string) []byte {
	version := uint32(2)
	for i := range x.entries {
		if x.entries[i].Flags&^flagAssumeValid != 0 {
			version = 3
			break
		}
	}
	size := idSize(format)
	data := make([]byte, 0, 12+len(x.entries)*(size+100)+len(x.undo)+size+8)
	data = append(data, "DIRC"...)
	data = binary.BigEndian.AppendUint32(data, version)
	data = binary.BigEndian.AppendUint32(data, uint32(len(x.entries)))
	for i := range x.entries {
		e := &x.entries[i]
		start, stat := len(data), e.stat
		if e.unsure {
			stat = fileStat{}
		}
		for _, value := range [...]uint32{stat.ctime, stat.ctimeNanos, stat.mtime, stat.mtimeNanos, stat.device, stat.node, e.Mode, stat.user, stat.group, stat.size} {
			data = binary.BigEndian.AppendUint32(data, value)
		}
		data = append(data, e.ID...)
		flags := uint16(e.Stage)<<12 | uint16(min(len(e.Path), 0xfff))
		if e.Flags&flagAssumeValid != 0 {
			flags |= 0x8000
		}
		extended := uint16(0)
		if e.Flags&flagSkipWorktree != 0 {
			extended |= 0x4000
		}
		if e.Flags&flagIntentToAdd != 0 {
			extended |= 0x2000
		}
		if extended != 0 {
			flags |= 0x4000
		}
		data = binary.BigEndian.AppendUint16(data, flags)
		if extended != 0 {
			data = binary.BigEndian.AppendUint16(data, extended)
		}
		data = append(data, e.Path...)
		for end := start + (len(data)-start+8)&^7; len(data) < end; {
			data = append(data, 0)
		}
	}
	if len(x.undo) > 0 {
		data = append(data, "REUC"...)
		data = binary.BigEndian.AppendUint32(data, uint32(len(x.undo)))
		data = append(data, x.undo...)
	}
	sum := newHash(format)
	sum.Write(data)
	return sum.Sum(data)
}

// identity names the staged files by their content.
func (x *index) identity() string {
	digest := sha256.New()
	buffer := []byte{}
	for i := range x.entries {
		e := &x.entries[i]
		buffer = binary.AppendUvarint(buffer[:0], uint64(len(e.Path)))
		buffer = append(append(buffer, e.Path...), e.Stage, e.Flags)
		buffer = append(binary.BigEndian.AppendUint32(buffer, e.Mode), e.ID...)
		_, _ = digest.Write(buffer)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// same ignores what Git remembers about the file.
func (e *indexEntry) same(other *indexEntry) bool {
	return e.Path == other.Path && e.Stage == other.Stage && e.Mode == other.Mode && e.ID == other.ID && e.Flags == other.Flags
}

// indexChange leads from one list of staged files to another.
type indexChange struct {
	// Entries hold all entries of every path that differs.
	Entries []indexEntry
	// Removed are paths without an entry.
	Removed []string
	Undo    []byte
}

// firstPath splits off the entries of the first path.
func firstPath(entries []indexEntry) (first, rest []indexEntry) {
	end := 1
	for end < len(entries) && entries[end].Path == entries[0].Path {
		end++
	}
	return entries[:end], entries[end:]
}

func (x *index) changeTo(next *index) indexChange {
	change := indexChange{Undo: next.undo}
	was, now := x.entries, next.entries
	for len(was) > 0 || len(now) > 0 {
		var old, current []indexEntry
		order := 0
		switch {
		case len(now) == 0:
			order = -1
		case len(was) == 0:
			order = 1
		default:
			order = strings.Compare(was[0].Path, now[0].Path)
		}
		if order <= 0 {
			old, was = firstPath(was)
		}
		if order >= 0 {
			current, now = firstPath(now)
		}
		if len(current) == 0 {
			change.Removed = append(change.Removed, old[0].Path)
		} else if !slices.EqualFunc(old, current, func(a, b indexEntry) bool { return a.same(&b) }) {
			change.Entries = append(change.Entries, current...)
		}
	}
	return change
}

// with returns the index after a change. Other entries keep what Git remembers
// about their files.
func (x *index) with(change indexChange) *index {
	replaced := map[string]bool{}
	for _, path := range change.Removed {
		replaced[path] = true
	}
	for i := range change.Entries {
		replaced[change.Entries[i].Path] = true
	}
	next := &index{entries: make([]indexEntry, 0, len(x.entries)+len(change.Entries)), undo: change.Undo}
	for i := range x.entries {
		if !replaced[x.entries[i].Path] {
			next.entries = append(next.entries, x.entries[i])
		}
	}
	next.entries = append(next.entries, change.Entries...)
	slices.SortFunc(next.entries, compareEntries)
	return next
}

// find returns the entry of a file without a conflict.
func (x *index) find(path string) (*indexEntry, bool) {
	i, found := slices.BinarySearchFunc(x.entries, indexEntry{Path: path}, compareEntries)
	if !found {
		return nil, false
	}
	return &x.entries[i], true
}
