package foldersync

import (
	"encoding/binary"
	"encoding/gob"
	"errors"
	"io/fs"
	"os"
	"slices"

	"github.com/jinyongp/devtools/internal/platformfs"
)

// stored is what one side remembers between exchanges. Losing it is safe: the
// next exchange then compares the whole content.
type stored struct {
	// State names Base, the entries that both sides had after the last exchange.
	State string
	Base  records
	// Extra are inputs and outputs. They only save reading them again.
	Extra records
	// Sent are the inputs that the remote copy holds.
	Sent []string
	// Writing and Removing were decided but perhaps not finished. What is found
	// done counts as common, so an interruption creates no conflict later.
	Writing  Entries
	Removing []string
}

const storedVersion = 1

func loadStored(path string) stored {
	var value struct {
		Version int
		Stored  stored
	}
	file, err := os.Open(path)
	if err != nil {
		return stored{}
	}
	defer file.Close()
	if gob.NewDecoder(file).Decode(&value) != nil || value.Version != storedVersion {
		return stored{}
	}
	return value.Stored
}

func (s stored) save(path string, flush bool) error {
	// An interrupted exchange can have left one.
	file, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = gob.NewEncoder(file).Encode(struct {
		Version int
		Stored  stored
	}{storedVersion, s})
	if err == nil && flush {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return platformfs.Rename(file.Name(), path)
}

// resume counts finished parts of an interrupted exchange as common.
func (s *stored) resume(now Entries) (changed bool) {
	if len(s.Writing) == 0 && len(s.Removing) == 0 {
		return false
	}
	written, removed := Entries{}, []string{}
	for _, e := range s.Writing {
		if have, found := find(now, e.Path); found && have.same(e) {
			written = append(written, e)
		}
	}
	for _, path := range s.Removing {
		if _, found := find(now, path); !found {
			removed = append(removed, path)
		}
	}
	s.Base = s.Base.patch(written, removed)
	s.Writing, s.Removing = nil, nil
	return len(written) > 0 || len(removed) > 0
}

// patch replaces entries and keeps the known file system state of the others.
func (list records) patch(changed Entries, removed []string) records {
	entries := patched(list.entries(), changed, removed)
	return entries.records(list)
}

// records adds the file system state of the first list that holds an entry.
func (list Entries) records(from ...records) records {
	result := make(records, len(list))
	for i, e := range list {
		result[i] = record{Entry: e, unsettled: true}
		for _, known := range from {
			if r, found := known.find(e.Path); found && r.same(e) {
				result[i] = r
				break
			}
		}
	}
	return result
}

// MarshalBinary stores the entries followed by their file system state.
func (list records) MarshalBinary() ([]byte, error) {
	b, _ := list.entries().MarshalBinary()
	b = append(binary.AppendUvarint(nil, uint64(len(b))), b...)
	for i := range list {
		r := &list[i]
		if r.Kind == Link {
			continue
		}
		b = binary.AppendUvarint(b, uint64(r.stamp.Mode))
		if r.Kind != File {
			continue
		}
		b = binary.AppendVarint(b, r.stamp.Size)
		b = binary.AppendVarint(b, r.stamp.Time)
		b = binary.AppendVarint(b, r.stamp.Change)
		b = binary.AppendUvarint(b, r.stamp.Node)
		if r.unsettled {
			b = append(b, 1)
		} else {
			b = append(b, 0)
		}
	}
	return b, nil
}

func (list *records) UnmarshalBinary(b []byte) error {
	r := reader{b: b}
	var entries Entries
	if err := entries.UnmarshalBinary(r.bytes(r.count())); err != nil {
		return err
	}
	result := make(records, len(entries))
	for i, e := range entries {
		result[i].Entry = e
		if e.Kind != Link {
			result[i].stamp.Mode = uint16(r.uvarint())
		}
		if e.Kind == File {
			result[i].stamp = Stamp{Mode: result[i].stamp.Mode, Size: r.varint(), Time: r.varint(), Change: r.varint(), Node: r.uvarint()}
			result[i].unsettled = r.bytes(1)[0] != 0
		}
	}
	if r.failed || len(r.b) != 0 || !slices.IsSortedFunc(entries, byPath) {
		return errEncoding
	}
	*list = result
	return nil
}

// merged replaces the records at and below the roots and those that now holds.
func (list records) merged(roots paths, now records) records {
	result := slices.DeleteFunc(slices.Clone(list), func(r record) bool {
		_, replaced := now.find(r.Path)
		return replaced || roots.cover(r.Path)
	})
	return sortRecords(append(result, now...))
}

// without removes the paths that the other list holds.
func (list records) without(other Entries) records {
	return slices.DeleteFunc(slices.Clone(list), func(r record) bool {
		_, found := find(other, r.Path)
		return found
	})
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}
