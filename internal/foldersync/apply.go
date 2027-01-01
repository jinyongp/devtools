package foldersync

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/platformfs"
)

// applier changes one folder after everything it needs was received.
type applier struct {
	folder string
	// seen holds the state that the scan found.
	seen records
	// mirror is set for the remote copy, where content that was never sent gives
	// way. Here such content stays.
	mirror bool
	// real caches directories that are not links.
	real map[string]bool
	// modes holds the permissions to set after the content of a directory.
	modes map[string]uint16
	// applied holds the state of what was written.
	applied map[string]record
	// removed holds the paths that remove was asked for and did not refuse.
	removed  map[string]bool
	spelling *spelling
}

// errChanged reports a path that no longer is what the scan found.
var errChanged = errors.New("the file changed during the exchange")

// errName reports a path that this file system stores as another one.
var errName = errors.New("the file system does not tell this name from another one")

func newApplier(folder string, seen records, mirror bool) *applier {
	return &applier{folder: folder, seen: seen, mirror: mirror, real: map[string]bool{}, modes: map[string]uint16{}, applied: map[string]record{}, removed: map[string]bool{}, spelling: newSpelling(folder)}
}

func (a *applier) path(path string) string {
	return filepath.Join(a.folder, filepath.FromSlash(path))
}

// unchanged checks that a path still is what the scan found, and returns its
// current state, nil when nothing exists.
func (a *applier) unchanged(path string) (fs.FileInfo, error) {
	old, known := a.seen.find(path)
	info, err := os.Lstat(a.path(path))
	if errors.Is(err, fs.ErrNotExist) {
		if known && old.Kind != Directory {
			return nil, errChanged
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now, _ := describe(path, info)
	if !known {
		if now.Kind == Directory {
			return info, nil
		}
		return info, errChanged
	}
	if now.Kind != old.Kind || now.Kind == File && now.stamp != old.stamp {
		return info, errChanged
	}
	if now.Kind == File && old.unsettled {
		// Two changes within one tick of the clock leave the same state.
		if digest, _, err := digestOf(a.path(path)); err != nil || digest != old.Digest {
			return info, errChanged
		}
	}
	if now.Kind == Link {
		if target, err := os.Readlink(a.path(path)); err != nil || target != old.Target {
			return info, errChanged
		}
	}
	return info, nil
}

// inside makes sure that the directory of a path exists, is not reached through
// a link and can be changed.
func (a *applier) inside(path string) error {
	directory := parent(path)
	if directory == "" || a.real[directory] {
		return nil
	}
	if err := a.inside(directory); err != nil {
		return err
	}
	info, err := os.Lstat(a.path(directory))
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errChanged
	}
	if _, made := a.applied[directory]; !made && !a.knows(directory) && a.spelling.of(directory) != directory {
		return errName
	}
	if err := a.open(directory, info); err != nil {
		return err
	}
	a.real[directory] = true
	return nil
}

// open allows changes in a directory until finish sets its permissions.
func (a *applier) open(path string, info fs.FileInfo) error {
	mode := info.Mode().Perm()
	if _, pending := a.modes[path]; !pending && mode&0700 != 0700 {
		a.modes[path] = uint16(mode)
	}
	if mode&0700 == 0700 {
		return nil
	}
	return os.Chmod(a.path(path), mode|0700)
}

// remove deletes a path. A directory with content that was not sent stays,
// unless the whole directory is gone on the other side.
func (a *applier) remove(path string, whole bool) error {
	err := a.removeUnchanged(path, whole)
	if err == nil {
		a.removed[path] = true
	}
	return err
}

func (a *applier) removeUnchanged(path string, whole bool) error {
	if err := a.inside(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	info, err := a.unchanged(path)
	if err != nil || info == nil {
		return err
	}
	delete(a.modes, path)
	delete(a.real, path)
	if whole && info.IsDir() {
		return os.RemoveAll(a.path(path))
	}
	err = platformfs.Remove(a.path(path))
	if err != nil && info.IsDir() {
		if children, readErr := os.ReadDir(a.path(path)); readErr == nil && len(children) > 0 {
			return nil
		}
	}
	return err
}

// removeAnyway deletes a path even when it changed after the scan.
func (a *applier) removeAnyway(path string) error {
	err := a.remove(path, false)
	if errors.Is(err, errChanged) {
		err = platformfs.Remove(a.path(path))
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// write creates or replaces a path. received is the file with its content, ""
// when the content is there already. force skips the check for changes.
func (a *applier) write(e Entry, received string, force bool) error {
	if err := a.inside(e.Path); err != nil {
		return err
	}
	info, err := a.unchanged(e.Path)
	if errors.Is(err, errChanged) && (force || a.mirror && !a.knows(e.Path)) {
		err = nil
	}
	if err != nil && (info == nil || a.knows(e.Path)) {
		return err
	}
	if info != nil && !a.knows(e.Path) {
		stored, respellErr := a.respell(e.Path, info)
		if respellErr != nil {
			return respellErr
		}
		if info = stored; info == nil {
			err = nil
		}
	}
	if err != nil {
		return err
	}
	target := a.path(e.Path)
	replaced := info != nil && (info.IsDir() != (e.Kind == Directory))
	if replaced {
		if info.IsDir() && (a.mirror || force) {
			err = os.RemoveAll(target)
		} else {
			err = platformfs.Remove(target)
		}
		if err != nil {
			return errChanged
		}
		delete(a.real, e.Path)
		delete(a.modes, e.Path)
	}
	switch e.Kind {
	case Directory:
		if info == nil || replaced {
			if err := os.Mkdir(target, 0700); err != nil {
				return err
			}
		} else if err := a.open(e.Path, info); err != nil {
			return err
		}
		a.modes[e.Path] = e.Mode
		a.applied[e.Path] = record{Entry: e}
		return nil
	case Link:
		if info != nil && !replaced {
			if err := platformfs.Remove(target); err != nil {
				return err
			}
		}
		if err := os.Symlink(e.Target, target); err != nil {
			return err
		}
		a.applied[e.Path] = record{Entry: e}
		return nil
	}
	at := modified(e)
	if received == "" {
		// The name can hold another file by now only after a mirror replaced it.
		if info == nil || replaced || !info.Mode().IsRegular() {
			return errChanged
		}
		if err := os.Chmod(target, fs.FileMode(e.Mode)); err != nil {
			return err
		}
		if err := os.Chtimes(target, at, at); err != nil {
			return err
		}
	} else if err := install(received, target, fs.FileMode(e.Mode), at); err != nil {
		return err
	}
	info, err = os.Lstat(target)
	if err != nil {
		return err
	}
	a.applied[e.Path] = record{Entry: e, stamp: StampOf(info)}
	return nil
}

// respell makes room for a path that exists under another spelling only. That
// one was renamed on the other side and still has content that was not sent, or
// it was never sent at all.
func (a *applier) respell(path string, info fs.FileInfo) (fs.FileInfo, error) {
	stored := a.spelling.of(path)
	if stored == path || stored == "" {
		return info, nil
	}
	if !a.mirror && !(info.IsDir() && a.removed[stored]) {
		return nil, errName
	}
	if info.IsDir() {
		return info, os.Rename(a.path(stored), a.path(path))
	}
	return nil, platformfs.Remove(a.path(stored))
}

// records returns the state of everything that was written.
func (a *applier) records() records {
	result := make(records, 0, len(a.applied))
	for _, r := range a.applied {
		result = append(result, r)
	}
	return sortRecords(result)
}

func modified(e Entry) time.Time { return time.Unix(0, e.Time) }

func (a *applier) knows(path string) bool {
	_, known := a.seen.find(path)
	return known
}

// finish sets the permissions of directories, the deepest first.
func (a *applier) finish() error {
	paths := make([]string, 0, len(a.modes))
	for path := range a.modes {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	var first error
	for _, path := range slices.Backward(paths) {
		if err := os.Chmod(a.path(path), fs.FileMode(a.modes[path])); err != nil && first == nil && !errors.Is(err, fs.ErrNotExist) {
			first = &PathError{Path: path, Err: err}
		}
		if r, written := a.applied[path]; written {
			if info, err := os.Lstat(a.path(path)); err == nil {
				r.stamp.Mode = uint16(info.Mode().Perm())
				a.applied[path] = r
			}
		}
	}
	clear(a.modes)
	return first
}

// install moves a received file to its place. Another file system needs a copy
// next to the target first, so that a reader never sees half a file.
func install(received, target string, mode fs.FileMode, at time.Time) error {
	if err := errors.Join(os.Chmod(received, mode), os.Chtimes(received, at, at)); err != nil {
		return err
	}
	if err := os.Rename(received, target); err == nil {
		return nil
	}
	source, err := os.Open(received)
	if err != nil {
		return err
	}
	defer source.Close()
	temporary, err := os.OpenFile(filepath.Join(filepath.Dir(target), TemporaryName()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	_, err = io.Copy(temporary, source)
	if err = errors.Join(err, temporary.Close()); err != nil {
		return err
	}
	if err := errors.Join(os.Chmod(temporary.Name(), mode), os.Chtimes(temporary.Name(), at, at)); err != nil {
		return err
	}
	return platformfs.Rename(temporary.Name(), target)
}

// order sorts removals so that content comes before its directory.
func order(paths []string) []string {
	paths = slices.Clone(paths)
	slices.SortFunc(paths, func(a, b string) int { return strings.Compare(b, a) })
	return paths
}
