package foldersync

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// settle is how long a file must have been unchanged before its stored digest
// is trusted. A second change within one tick of the clock is invisible.
const settle = 2 * time.Second

// PathError names the file that stopped an exchange.
type PathError struct {
	// Remote is set when the file is in the remote copy.
	Remote bool
	Path   string
	Err    error
}

func (e *PathError) Error() string { return e.Path + ": " + e.Err.Error() }
func (e *PathError) Unwrap() error { return e.Err }

// record is an entry with the file system state in which it was seen. A later
// scan that finds the same state does not read the file again.
type record struct {
	Entry
	stamp stamp
	// unsettled records are read again by the next scan.
	unsettled bool
}

// stamp is the state that the file system reports. Only its mode is set for
// directories.
type stamp struct {
	size, time, change int64
	node               uint64
	mode               uint16
}

type records []record

func (list records) entries() Entries {
	result := make(Entries, len(list))
	for i := range list {
		result[i] = list[i].Entry
	}
	return result
}

func (list records) find(path string) (record, bool) {
	i, found := slices.BinarySearchFunc(list, path, func(r record, path string) int { return strings.Compare(r.Path, path) })
	if !found {
		return record{}, false
	}
	return list[i], true
}

func sortRecords(list records) records {
	slices.SortFunc(list, func(a, b record) int { return strings.Compare(a.Path, b.Path) })
	return list
}

// scanner reads a folder in parallel.
type scanner struct {
	ctx     context.Context
	folder  string
	rules   *selector
	known   []records
	started time.Time

	slots chan struct{}
	wait  sync.WaitGroup
	mu    sync.Mutex
	found records
	err   error
	// reads counts the files that had to be read.
	reads atomic.Int64
}

func newScanner(ctx context.Context, folder string, known ...records) *scanner {
	return &scanner{ctx: ctx, folder: folder, known: known, started: time.Now(), slots: make(chan struct{}, max(4, runtime.GOMAXPROCS(0)))}
}

func (s *scanner) fail(path string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			s.err = err
		} else {
			s.err = &PathError{Path: path, Err: err}
		}
	}
}

func (s *scanner) failed() bool {
	if err := s.ctx.Err(); err != nil {
		s.fail("", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err != nil
}

func (s *scanner) path(path string) string { return filepath.Join(s.folder, filepath.FromSlash(path)) }

// selected returns the entries that the rules send, and those of also, which
// were sent before and are followed even when a pattern matches now.
func (s *scanner) selected(rules Rules, also records) (records, error) {
	s.rules = rules.selector()
	s.wait.Go(func() { s.directory("", nil) })
	s.wait.Wait()
	if s.err != nil {
		return nil, s.err
	}
	missing := []string{}
	if len(rules.Tracked) > 0 || len(also) > 0 {
		seen := make(map[string]bool, len(s.found))
		for i := range s.found {
			seen[s.found[i].Path] = true
		}
		for _, path := range rules.Tracked {
			if validPath(path) && !seen[path] && !s.excludedAbove(path) {
				for p := path; p != "" && !seen[p]; p = parent(p) {
					seen[p], missing = true, append(missing, p)
				}
			}
		}
		for i := range also {
			if path := also[i].Path; !seen[path] {
				seen[path], missing = true, append(missing, path)
			}
		}
	}
	// A file renamed in letter case only is not there under its old name.
	names := newSpelling(s.folder)
	missing = slices.DeleteFunc(missing, func(path string) bool { return !names.exact(path) })
	return s.read(missing)
}

// excludedAbove applies remote.exclude to a path and its parents.
func (s *scanner) excludedAbove(path string) bool {
	for i := range path {
		if path[i] == '/' && s.rules.excluded(path[:i], true) {
			return true
		}
	}
	return s.rules.excluded(path, false)
}

// everything returns all entries at and below the roots and the single ones,
// without any rule. Missing paths are left out.
func (s *scanner) everything(roots, single []string) (records, error) {
	missing, seen := []string{}, paths{}
	for _, path := range slices.Concat(roots, single) {
		for p := path; p != "" && !seen[p]; p = parent(p) {
			seen[p], missing = true, append(missing, p)
		}
	}
	all := pathsOf(roots)
	for path := range all {
		if all.cover(parent(path)) {
			continue
		}
		if info, err := s.lstat(path); err == nil && info.IsDir() {
			s.wait.Go(func() { s.directory(path, nil) })
		}
	}
	s.wait.Wait()
	if s.err != nil {
		return nil, s.err
	}
	result, err := s.read(missing)
	return slices.CompactFunc(result, func(a, b record) bool { return a.Path == b.Path }), err
}

// lstat does not follow a link in any part of the path.
func (s *scanner) lstat(path string) (fs.FileInfo, error) {
	for i := range path {
		if path[i] == '/' {
			info, err := os.Lstat(s.path(path[:i]))
			if err != nil {
				return nil, err
			}
			if !info.IsDir() {
				return nil, fs.ErrNotExist
			}
		}
	}
	return os.Lstat(s.path(path))
}

// read adds single paths that exist and then the digests.
func (s *scanner) read(paths []string) (records, error) {
	for _, path := range paths {
		info, err := s.lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, &PathError{Path: path, Err: err}
		}
		s.add(path, info)
	}
	s.digest()
	if s.err != nil {
		return nil, s.err
	}
	// Files that disappeared while they were read have no kind.
	s.found = slices.DeleteFunc(s.found, func(r record) bool { return r.Kind == 0 })
	return sortRecords(s.found), nil
}

func (s *scanner) directory(path string, outer *scope) {
	s.slots <- struct{}{}
	children, err := os.ReadDir(s.path(path))
	<-s.slots
	if errors.Is(err, fs.ErrNotExist) && path != "" {
		return
	}
	if err != nil {
		s.fail(path, err)
		return
	}
	if s.failed() {
		return
	}
	inner := outer
	if s.rules != nil {
		hasGit, hasIgnore := false, false
		for _, child := range children {
			hasGit = hasGit || child.Name() == ".git"
			hasIgnore = hasIgnore || child.Name() == ".gitignore" && child.Type().IsRegular()
		}
		if inner, err = s.rules.enter(s.folder, path, outer, hasGit, hasIgnore); err != nil {
			s.fail(joined(path, ".gitignore"), err)
			return
		}
	}
	local := make(records, 0, len(children))
	for _, child := range children {
		if isGitDirectory(child.Name()) {
			continue
		}
		if isTemporary(child.Name()) {
			s.discard(joined(path, child.Name()), child)
			continue
		}
		name, isDirectory := joined(path, child.Name()), child.IsDir()
		if s.rules != nil && (s.rules.excluded(name, isDirectory) || inner.ignored(name, isDirectory)) {
			continue
		}
		info, err := child.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			s.fail(name, err)
			return
		}
		if r, ok := describe(name, info); ok {
			local = append(local, r)
		}
		if info.IsDir() {
			s.wait.Go(func() { s.directory(name, inner) })
		}
	}
	s.mu.Lock()
	s.found = append(s.found, local...)
	s.mu.Unlock()
}

const temporaryPrefix = ".devtools-"

// TemporaryName returns a name for something in a folder that is not complete.
// Scans leave it out.
func TemporaryName() string { return temporaryPrefix + rand.Text() }

func isTemporary(name string) bool {
	rest, found := strings.CutPrefix(name, temporaryPrefix)
	return found && len(rest) == len(rand.Text()) && strings.Trim(rest, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == ""
}

// abandoned is the age at which something incomplete belongs to no running
// exchange any more.
const abandoned = time.Hour

// discard removes what a killed exchange left behind.
func (s *scanner) discard(path string, item fs.DirEntry) {
	info, err := item.Info()
	if err != nil {
		return
	}
	stamp := stampOf(info)
	if s.started.Sub(time.Unix(0, max(info.ModTime().UnixNano(), stamp.change))) > abandoned {
		_ = os.RemoveAll(s.path(path))
	}
}

func joined(directory, name string) string {
	if directory == "" {
		return name
	}
	return directory + "/" + name
}

func (s *scanner) add(path string, info fs.FileInfo) {
	if r, ok := describe(path, info); ok {
		s.found = append(s.found, r)
	}
}

func describe(path string, info fs.FileInfo) (record, bool) {
	r := record{Entry: Entry{Path: path}}
	switch mode := info.Mode(); {
	case mode.IsRegular():
		r.Kind, r.Mode, r.Size, r.Time, r.stamp = File, uint16(mode.Perm()), info.Size(), info.ModTime().UnixNano(), stampOf(info)
	case mode.IsDir():
		r.Kind, r.Mode = Directory, uint16(mode.Perm())
		r.stamp.mode = r.Mode
	case mode&fs.ModeSymlink != 0:
		r.Kind = Link
	default:
		return r, false
	}
	return r, true
}

// digest fills in the content of files and links. It reads only links and files
// whose state differs from the known records.
func (s *scanner) digest() {
	unread := make(chan *record)
	var workers sync.WaitGroup
	for range cap(s.slots) {
		workers.Go(func() {
			for r := range unread {
				if !s.failed() {
					s.readContent(r)
				}
			}
		})
	}
	for i := range s.found {
		if r := &s.found[i]; !s.reuse(r) {
			unread <- r
		}
	}
	close(unread)
	workers.Wait()
}

func (s *scanner) reuse(r *record) bool {
	for _, known := range s.known {
		old, ok := known.find(r.Path)
		if !ok || old.Kind != r.Kind || old.stamp == (stamp{}) {
			continue
		}
		// Not every file system stores the permissions that it was given.
		if old.stamp.mode == r.stamp.mode {
			r.Mode = old.Mode
		}
		if r.Kind != File || old.stamp.time != r.stamp.time || old.Size != r.Size {
			continue
		}
		// A file system can store a coarser time than the one that was sent.
		r.Time = old.Time
		if old.stamp == r.stamp && !old.unsettled {
			r.Digest = old.Digest
			return true
		}
	}
	return r.Kind == Directory
}

func (s *scanner) readContent(r *record) {
	if r.Kind == Link {
		target, err := os.Readlink(s.path(r.Path))
		if err != nil {
			s.vanished(r, err)
			return
		}
		r.Target = target
		return
	}
	file, err := os.Open(s.path(r.Path))
	if err != nil {
		s.vanished(r, err)
		return
	}
	defer file.Close()
	s.reads.Add(1)
	digest := sha256.New()
	size, err := io.Copy(digest, file)
	if err != nil {
		s.fail(r.Path, err)
		return
	}
	r.Size = size
	digest.Sum(r.Digest[:0])
	r.unsettled = s.started.Sub(time.Unix(0, r.stamp.time)) < settle
}

func (s *scanner) vanished(r *record, err error) {
	if errors.Is(err, fs.ErrNotExist) {
		r.Kind = 0
		return
	}
	s.fail(r.Path, err)
}
