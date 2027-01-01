package gitsync

import (
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/jinyongp/devtools/internal/platformfs"
)

// remembered is what one side keeps about a repository between exchanges. Both
// sides then had the same state.
type remembered struct {
	Version int
	// Root and Directory are paths in the folder. Directory is the Git directory
	// of the copy.
	Root, Directory string
	Format          string
	State           state
	// Setup names the settings that were sent, and Shallow is the list of commits
	// whose parents they said to be missing.
	Setup   string
	Shallow []byte
	// Only the remote side keeps these. Initial are the settings that Git chose
	// for the file system when it created the copy.
	Initial string
	Hidden  []string
}

const rememberedVersion = 1

type store struct{ directory string }

const storeName = 20

func (s store) file(root string) string {
	digest := sha256.Sum256([]byte(root))
	return filepath.Join(s.directory, hex.EncodeToString(digest[:])[:storeName])
}

// index is a file of its own, because most exchanges do not need it. Its name
// tells which state it belongs to.
func (s store) index(value *remembered) string {
	return s.file(value.Root) + "." + value.State.Index[:storeName]
}

// load returns nil when nothing usable is there, which makes the next exchange
// compare everything.
func (s store) load(root string) *remembered {
	value, err := loadRemembered(s.file(root))
	if err != nil || value.Root != root {
		return nil
	}
	return value
}

func loadRemembered(path string) (*remembered, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	value := &remembered{}
	if err := gob.NewDecoder(file).Decode(value); err != nil {
		return nil, err
	}
	if value.Version != rememberedVersion {
		return nil, errors.New("another version wrote the file")
	}
	return value, nil
}

// all returns everything that is remembered.
func (s store) all() []*remembered {
	entries, _ := os.ReadDir(s.directory)
	list := []*remembered{}
	for _, entry := range entries {
		if len(entry.Name()) != storeName || !entry.Type().IsRegular() {
			continue
		}
		if value, err := loadRemembered(filepath.Join(s.directory, entry.Name())); err == nil {
			list = append(list, value)
		}
	}
	return list
}

// staged returns the staged files of the remembered state.
func (s store) staged(value *remembered, format string) (*index, error) {
	data, err := os.ReadFile(s.index(value))
	if err != nil {
		return nil, err
	}
	staged, err := parseIndex(data, format)
	if err == nil && staged.identity() != value.State.Index {
		err = errIndex
	}
	return staged, err
}

func (s store) save(value *remembered, staged *index, format string) error {
	value.Version = rememberedVersion
	if err := os.MkdirAll(s.directory, 0700); err != nil {
		return err
	}
	path, old := s.file(value.Root), s.load(value.Root)
	if old == nil || old.State.Index != value.State.Index {
		plain := &index{entries: slices.Clone(staged.entries), undo: staged.undo}
		for i := range plain.entries {
			plain.entries[i].stat = fileStat{}
		}
		if err := replaceBy(path+".new", s.index(value), plain.encode(format)); err != nil {
			return err
		}
	} else if old.Setup == value.Setup && old.State.name() == value.State.name() && old.Directory == value.Directory && slices.Equal(old.Hidden, value.Hidden) && old.Initial == value.Initial {
		return nil
	}
	file, err := newFile(path + ".new")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = firstError(gob.NewEncoder(file).Encode(value), file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := platformfs.Rename(file.Name(), path); err != nil {
		return err
	}
	s.keep(value.Root, s.index(value))
	return nil
}

// keep removes the index files of other states.
func (s store) keep(root, index string) {
	paths, _ := filepath.Glob(s.file(root) + ".*")
	for _, path := range paths {
		if path != index {
			_ = os.Remove(path)
		}
	}
}

func (s store) forget(root string) {
	_ = os.Remove(s.file(root))
	s.keep(root, "")
}

// unfinished returns a new directory for a repository that is not complete.
func (s store) unfinished() (string, error) {
	if err := os.MkdirAll(s.directory, 0700); err != nil {
		return "", err
	}
	return os.MkdirTemp(s.directory, "new-")
}

// clean removes those that were not put in place. No other exchange may run.
func (s store) clean() {
	stale, _ := filepath.Glob(filepath.Join(s.directory, "new-*"))
	for _, path := range stale {
		_ = os.RemoveAll(path)
	}
}
