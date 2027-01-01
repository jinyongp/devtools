package foldersync

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/jinyongp/devtools/internal/maintenance"
)

// Remote is the copy of a folder on the remote side. Directory is private and
// belongs to one sending folder.
type Remote struct {
	Directory string
	// Name is the last part of the path of the copy.
	Name string
	// Tracked lists the files that Git manages in the repositories of the copy. It
	// is nil when there is no Git.
	Tracked func(repositories []Repository) ([]string, error)
	// Open answers for a repository that a command made in the copy, as it does in
	// the rules.
	Open func(root string) (Repository, []string, error)
	// Started are the outputs that existed when the command started. One that is
	// gone afterwards was deleted by the command.
	Started []string
	// Settled is called when the files of the exchange are in place.
	Settled func(Files)
}

// Folder is where commands run.
func (r Remote) Folder() string { return filepath.Join(r.Directory, "files", r.Name) }

// Existing returns the given paths that exist now.
func (r Remote) Existing(paths []string) []string {
	result := []string{}
	for _, path := range paths {
		if exists(filepath.Join(r.Folder(), filepath.FromSlash(path))) {
			result = append(result, path)
		}
	}
	return result
}

// flushEach is the number of files up to which each is flushed to the disk by
// itself. More are faster to flush together.
const flushEach = 64

// Serve answers one exchange. Only one runs at a time for a folder, and running
// commands do not wait for it.
func (r Remote) Serve(ctx context.Context, connection io.ReadWriter) error {
	s := newStream(connection)
	var ask hello
	if err := s.Receive(&ask); err != nil {
		return err
	}
	unlock, err := r.lock(ctx, s)
	if err != nil {
		return s.refuse(err)
	}
	defer unlock()
	e := &remoteExchange{Remote: r, ctx: ctx, stream: s, ask: ask, file: filepath.Join(r.Directory, "state")}
	answer, err := e.prepare()
	if err != nil {
		return s.refuse(err)
	}
	if err := errors.Join(s.Send(answer), s.Flush()); err != nil {
		return err
	}
	if err := e.deliver(); err != nil {
		return err
	}
	result, err := e.accept()
	if err != nil {
		result = done{Failure: failureOf(err)}
	}
	return errors.Join(err, s.Send(result), s.Flush())
}

// refuse reports an error before the exchange changed anything.
func (s *stream) refuse(err error) error {
	return errors.Join(err, s.Send(state{Failure: failureOf(err)}), s.Flush())
}

// lock also creates the private directory.
func (r Remote) lock(ctx context.Context, s *stream) (func(), error) {
	path := filepath.Join(r.Directory, "lock")
	unlock, free, err := maintenance.TryLockExclusive(ctx, path)
	if err != nil || free {
		return unlock, err
	}
	if err := errors.Join(s.Send(state{Waiting: true}), s.Flush()); err != nil {
		return nil, err
	}
	return maintenance.LockExclusive(ctx, path)
}

type remoteExchange struct {
	Remote
	ctx    context.Context
	stream *stream
	ask    hello
	file   string
	kept   stored
	// seen are the selected entries as the scan found them, and extra the inputs
	// and outputs. now is what the copy holds for the common state.
	seen, extra records
	now         Entries
	// reads counts the files whose remembered state was of no use.
	reads int64
}

func (e *remoteExchange) prepare() (state, error) {
	folder := e.Folder()
	e.kept = loadStored(e.file)
	if !exists(folder) {
		// Without the files the remembered state would look like deleted files.
		e.kept = stored{}
		if err := os.MkdirAll(folder, 0700); err != nil {
			return state{}, err
		}
	}
	if err := clean(e.Directory); err != nil {
		return state{}, err
	}
	rules := e.ask.Rules
	rules.Open = e.Open
	if e.Tracked != nil {
		tracked, err := e.Tracked(rules.Repositories)
		if err != nil {
			return state{}, err
		}
		rules.Tracked = append(slices.Clone(rules.Tracked), tracked...)
	}
	known := []records{e.kept.Base, e.kept.Extra}
	var err error
	scan := newScanner(e.ctx, folder, known...)
	if e.seen, err = scan.selected(rules, e.kept.Base); err != nil {
		return state{}, err
	}
	e.reads = scan.reads.Load()
	e.now = e.seen.entries()
	if e.kept.resume(e.now) {
		e.kept.State = e.kept.Base.entries().identity()
	}
	answer := state{Known: e.ask.State != "" && e.ask.State == e.kept.State, Sent: e.kept.Sent}
	if !answer.Known {
		answer.Base = e.kept.Base.entries()
	}
	answer.Changed, answer.Removed = difference(e.kept.Base.entries(), e.now)
	for _, path := range slices.Concat(e.ask.Inputs, e.ask.Outputs) {
		if !ValidPath(path) {
			return state{}, &PathError{Path: path, Err: errors.New("the path is invalid")}
		}
	}
	extra := func(roots, single []string) (Entries, error) {
		if len(roots)+len(single) == 0 {
			return nil, nil
		}
		found, err := newScanner(e.ctx, folder, known...).everything(roots, single)
		if err != nil {
			return nil, err
		}
		found = found.without(e.now)
		e.extra = e.extra.merged(nil, found)
		return found.entries(), nil
	}
	if answer.Inputs, err = extra(e.ask.Inputs, e.kept.Sent); err != nil {
		return state{}, err
	}
	if answer.Outputs, err = extra(e.ask.Outputs, nil); err != nil {
		return state{}, err
	}
	for _, path := range e.Started {
		if slices.Contains(e.ask.Outputs, path) && !exists(filepath.Join(folder, filepath.FromSlash(path))) {
			answer.Deleted = append(answer.Deleted, path)
		}
	}
	answer.Traits, err = probe(e.Directory)
	return answer, err
}

// deliver sends the files that the other side asks for. Their sent content is
// what both sides have in common afterwards.
func (e *remoteExchange) deliver() error {
	var ask fetch
	if err := e.stream.Receive(&ask); err != nil {
		return err
	}
	// Without a request the other side does not read but goes on sending.
	if len(ask.Paths) == 0 {
		return nil
	}
	sent, gone := Entries{}, map[string]bool{}
	for _, path := range ask.Paths {
		entry, selected := find(e.now, path)
		if !selected {
			r, found := e.extra.find(path)
			if !found {
				if err := e.stream.Send(chunk{Last: true, Gone: true}); err != nil {
					return err
				}
				continue
			}
			entry = r.Entry
		}
		actual, exists, err := e.stream.sendFile(e.Folder(), entry)
		if err != nil {
			return errors.Join(err, e.stream.Send(chunk{Last: true, Failure: failureOf(err)}), e.stream.Flush())
		}
		switch {
		case !selected:
		case !exists:
			gone[path] = true
		case !actual.same(entry):
			sent = append(sent, actual)
		}
	}
	e.now = settleSent(e.now, e.kept.Base.entries(), sent, gone)
	return e.stream.Flush()
}

// settleSent replaces entries that changed while they were sent. A file that
// disappeared keeps its earlier common entry, so the next exchange sees it.
func settleSent(now, base, sent Entries, gone map[string]bool) Entries {
	if len(sent) == 0 && len(gone) == 0 {
		return now
	}
	removed := []string{}
	for path := range gone {
		if old, found := find(base, path); found {
			sent = append(sent, old)
		} else {
			removed = append(removed, path)
		}
	}
	slices.SortFunc(sent, byPath)
	return patched(now, sent, removed)
}

// accept receives everything first and then changes the copy.
func (e *remoteExchange) accept() (done, error) {
	var change push
	if err := e.stream.Receive(&change); err != nil {
		return done{}, err
	}
	e.now = settleSent(e.now, e.kept.Base.entries(), nil, pathsOf(change.Left))
	box := newInbox(e.Directory)
	defer box.close()
	files := 0
	for _, list := range [][]changeEntry{change.Write, change.Inputs} {
		for _, c := range list {
			if !ValidPath(c.Entry.Path) {
				box.failed = &PathError{Path: c.Entry.Path, Err: errors.New("the path is invalid")}
			}
			if c.Content {
				files++
			}
		}
	}
	for _, list := range [][]changeEntry{change.Write, change.Inputs} {
		for i, c := range list {
			if !c.Content {
				continue
			}
			entry, found, err := box.receiveFile(e.stream, c.Entry.Path, files <= flushEach)
			if err != nil {
				return done{}, err
			}
			if !found {
				// It was deleted in the meantime, which the next exchange sends.
				list[i].Entry.Kind = 0
				continue
			}
			list[i].Entry = entry
		}
	}
	if box.failed != nil {
		return done{}, box.failed
	}
	return e.apply(change, box, files)
}

func (e *remoteExchange) apply(change push, box *inbox, files int) (done, error) {
	wanted := Entries{}
	for _, c := range change.Write {
		if c.Entry.Kind != 0 {
			wanted = append(wanted, c.Entry)
		}
	}
	if len(wanted)+len(change.Remove)+len(change.Inputs)+len(change.RemoveInputs)+len(e.ask.Inputs)+len(e.ask.Outputs) == 0 &&
		e.reads == 0 && slices.Equal(e.now, e.kept.Base.entries()) && e.kept.State != "" && slices.Equal(change.Sent, e.kept.Sent) {
		e.settled(e.kept.Base, nil)
		return done{State: e.kept.State}, nil
	}
	next := e.kept
	if len(wanted) > 0 || len(change.Remove) > 0 {
		next.Writing, next.Removing = wanted, change.Remove
		if err := next.save(e.file, true); err != nil {
			return done{}, err
		}
	}
	all := sortRecords(append(slices.Clone(e.seen), e.extra...))
	a := newApplier(e.Folder(), all, true)
	busy, err := e.change(a, change, box)
	if err = errors.Join(err, a.finish()); err != nil {
		return done{}, err
	}
	if files > flushEach {
		flushFolder(e.Folder())
	}
	base := e.kept.Base.entries()
	final := patched(e.now, wanted, change.Remove)
	if len(busy) > 0 {
		old, removed := Entries{}, []string{}
		for _, path := range busy {
			if entry, found := find(base, path); found {
				old = append(old, entry)
			} else {
				removed = append(removed, path)
			}
		}
		slices.SortFunc(old, byPath)
		final = patched(final, old, removed)
	}
	applied := a.records()
	next = stored{Base: final.records(applied, e.seen), Extra: e.kept.Extra, Sent: change.Sent}
	if len(e.ask.Inputs)+len(e.ask.Outputs)+len(change.Inputs)+len(change.RemoveInputs) > 0 {
		next.Extra = next.Extra.merged(pathsOf(e.ask.Inputs, e.ask.Outputs, change.RemoveInputs), e.extra.without(applied.entries()))
		next.Extra = next.Extra.merged(nil, applied.without(final))
	}
	next.State = final.identity()
	if err := next.save(e.file, true); err != nil {
		return done{}, err
	}
	e.settled(next.Base, applied)
	return done{State: next.State, Busy: busy}, nil
}

func (e *remoteExchange) settled(list, written records) {
	if e.Settled != nil {
		e.Settled(Files{lists: []records{list}, written: written})
	}
}

// change applies the removals and then the writes, and returns the paths that
// a running command changed in the meantime.
func (e *remoteExchange) change(a *applier, change push, box *inbox) (busy []string, err error) {
	whole := pathsOf(change.Whole)
	for _, path := range order(append(slices.Clone(change.Remove), change.RemoveInputs...)) {
		err := a.remove(path, whole[path])
		if errors.Is(err, errChanged) {
			busy = append(busy, path)
		} else if err != nil {
			return nil, &PathError{Path: path, Err: err}
		}
	}
	writes := append(slices.Clone(change.Write), change.Inputs...)
	if runtime.GOOS == "windows" {
		targetsFirst(writes)
	}
	for _, c := range writes {
		if c.Entry.Kind == 0 {
			busy = append(busy, c.Entry.Path)
			continue
		}
		err := a.write(c.Entry, box.files[c.Entry.Path].file, false)
		if errors.Is(err, errChanged) {
			busy = append(busy, c.Entry.Path)
		} else if err != nil {
			return nil, &PathError{Path: c.Entry.Path, Err: err}
		}
	}
	return busy, nil
}

// targetsFirst moves links behind what they lead to, which tells Windows whether
// a new link is one to a directory.
func targetsFirst(list []changeEntry) {
	links := map[string]Entry{}
	for _, c := range list {
		if c.Entry.Kind == Link {
			links[c.Entry.Path] = c.Entry
		}
	}
	steps := func(e Entry) (n int) {
		for more := e.Kind == Link; more && n <= len(links); n++ {
			e, more = links[path.Join(path.Dir(e.Path), e.Target)]
		}
		return n
	}
	slices.SortStableFunc(list, func(a, b changeEntry) int { return steps(a.Entry) - steps(b.Entry) })
}
