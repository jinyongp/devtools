package foldersync

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/maintenance"
)

// Local is a folder here whose remote copy is kept equal.
type Local struct {
	Folder string
	// Private holds what is remembered about one remote copy.
	Private string
	// Kept receives remote versions of files that also changed here.
	Kept string
	// Waiting is called when another exchange of the same folder is running.
	Waiting func()
	// Last is called before the end of the content leaves. From then on, the remote
	// side can have all of it, also when Run fails.
	Last func()
	// Settled is called when the files here are final and their content was sent,
	// before the remote side has them in place.
	Settled func(Files)
}

// Request describes one exchange.
type Request struct {
	Rules Rules
	// Inputs are ignored files and directories to send. Declared are the inputs
	// of every command. The remote copy keeps those and loses earlier ones.
	Inputs, Declared []string
	// Outputs are ignored files and directories to get back.
	Outputs []string
	// Kept is what an exchange kept that broke off and is repeated now. It is
	// not kept again.
	Kept []Kept
}

// Result tells what an exchange changed.
type Result struct {
	// Sent and Received count files and links. Received leaves out the outputs.
	Sent, Received int
	// Outputs are the requested outputs that changed here.
	Outputs []string
	Kept    []Kept
	// Left are remote paths that the file system here does not tell from
	// another path. They stay on the remote side only.
	Left []string
}

// Kept is a path that changed on both sides. The version here stayed.
type Kept struct {
	Path string
	// Saved is the file with the remote version, "" when the remote side deleted
	// the path.
	Saved string
	// version is the remote one, empty when the path was deleted.
	version Entry
}

// InputMissingError names an input that does not exist.
type InputMissingError struct{ Path string }

func (e *InputMissingError) Error() string { return "the input " + e.Path + " does not exist" }

// NamesError lists names that the remote file system cannot hold.
type NamesError struct{ Paths []string }

func (e *NamesError) Error() string {
	return "the remote file system cannot hold " + strings.Join(e.Paths, ", ")
}

// LinksError lists links that the remote user cannot create.
type LinksError struct{ Paths []string }

func (e *LinksError) Error() string {
	return "the remote user cannot create the links " + strings.Join(e.Paths, ", ")
}

// Exchange is ready to run. The caller must close it.
type Exchange struct {
	Local
	request Request
	unlock  func()
	file    string
	kept    stored
	// seen are the selected entries, and inputs and outputs the others.
	seen, inputs, outputs records
	// reads counts the files whose remembered state was of no use.
	reads int64
}

// Prepare reads the folder and reports what would stop the exchange, without a
// connection.
func (l Local) Prepare(ctx context.Context, request Request) (*Exchange, error) {
	// Locking creates the private directory.
	path := filepath.Join(l.Private, "lock")
	unlock, free, err := maintenance.TryLockExclusive(ctx, path)
	if err == nil && !free {
		if l.Waiting != nil {
			l.Waiting()
		}
		unlock, err = maintenance.LockExclusive(ctx, path)
	}
	if err != nil {
		return nil, err
	}
	x := &Exchange{Local: l, request: request, unlock: unlock, file: filepath.Join(l.Private, "state")}
	if err = clean(l.Private); err == nil {
		err = x.read(ctx)
	}
	if err != nil {
		x.Close()
		return nil, err
	}
	return x, nil
}

// Close lets the next exchange of the folder start.
func (x *Exchange) Close() { x.unlock() }

func (x *Exchange) read(ctx context.Context) error {
	if err := x.request.Rules.check(x.Folder); err != nil {
		return err
	}
	x.kept = loadStored(x.file)
	known := []records{x.kept.Base, x.kept.Extra}
	var err error
	scan := newScanner(ctx, x.Folder, known...)
	if x.seen, err = scan.selected(x.request.Rules, nil); err != nil {
		return err
	}
	x.reads = scan.reads.Load()
	rules := &x.request.Rules
	rules.Repositories, rules.Tracked = append(slices.Clone(rules.Repositories), scan.rules.opened...), scan.tracked
	for _, path := range slices.Concat(x.request.Inputs, x.request.Outputs) {
		if !ValidPath(path) {
			return &PathError{Path: path, Err: errors.New("the path must stay inside the project")}
		}
	}
	scanner := newScanner(ctx, x.Folder, known...)
	for _, path := range x.request.Inputs {
		if _, err := scanner.lstat(path); err != nil {
			return &InputMissingError{Path: path}
		}
	}
	if x.inputs, err = scanner.everything(x.request.Inputs, nil); err != nil {
		return err
	}
	if x.outputs, err = newScanner(ctx, x.Folder, known...).everything(x.request.Outputs, nil); err != nil {
		return err
	}
	selected := x.seen.entries()
	x.inputs, x.outputs = x.inputs.without(selected), x.outputs.without(selected)
	return nil
}

// Run makes both sides equal. An error after the remote side answered can leave
// a part done, which the next exchange completes.
func (x *Exchange) Run(ctx context.Context, connection io.ReadWriter) (Result, error) {
	s := newStream(connection)
	ask := hello{State: x.kept.State, Rules: x.request.Rules, Inputs: x.request.Inputs, Outputs: x.request.Outputs}
	if err := errors.Join(s.Send(ask), s.Flush()); err != nil {
		return Result{}, err
	}
	answer, err := x.answer(s)
	if err != nil {
		return Result{}, err
	}
	r := run{Exchange: x, stream: s, answer: answer}
	return r.run()
}

func (x *Exchange) answer(s *stream) (state, error) {
	for {
		var answer state
		if err := s.Receive(&answer); err != nil {
			return answer, err
		}
		if answer.Failure != nil {
			return answer, answer.Failure.err()
		}
		if !answer.Waiting {
			return answer, answer.check()
		}
		if x.Waiting != nil {
			x.Waiting()
		}
	}
}

// check rejects entries that could lead outside the folder.
func (s state) check() error {
	for _, list := range []Entries{s.Base, s.Changed, s.Inputs, s.Outputs} {
		for i, e := range list {
			if !ValidPath(e.Path) || e.Kind < File || e.Kind > Link || i > 0 && list[i-1].Path >= e.Path {
				return &PathError{Remote: true, Path: e.Path, Err: errors.New("the remote side sent an invalid path")}
			}
		}
	}
	return nil
}

// run is the part of an exchange after the remote side answered.
type run struct {
	*Exchange
	stream *stream
	answer state
	base   Entries
	remote Entries
	result Result
	// left are source files that the file system here cannot hold.
	left []string
	// keptIn is the directory for the versions that this run keeps.
	keptIn string
}

func (r *run) run() (Result, error) {
	base := r.kept.Base
	if !r.answer.Known {
		base = r.answer.Base.records(r.kept.Base)
	}
	r.remote = patched(base.entries(), r.answer.Changed, r.answer.Removed)
	// What an interrupted exchange applied here came from the remote side. The
	// rest is not here yet.
	local := r.seen.entries()
	common := stored{Base: base, Writing: r.kept.Writing, Removing: r.kept.Removing}
	common.resume(local)
	r.base = common.Base.entries()

	p := merge(r.base, local, r.remote)
	if r.adds(p.toRemote) {
		if names := r.answer.Traits.unsupported(p.final, r.inputs.entries()); len(names) > 0 {
			return Result{}, &NamesError{Paths: names}
		}
		if links := r.answer.Traits.links(p.final, r.inputs.entries()); len(links) > 0 {
			return Result{}, &LinksError{Paths: links}
		}
	}
	outputs := r.planOutputs(p.final)
	box := newInbox(r.Private)
	defer box.close()
	sent, gone, err := r.fetch(box, p, outputs)
	if err != nil {
		return Result{}, err
	}
	p.final = settleSent(p.final, r.base, sent, gone)
	applied, err := r.applyHere(p, outputs, box, gone)
	if err != nil {
		return r.result, err
	}
	p.final = settleSent(p.final, r.base, nil, pathsOf(r.left))
	return r.result, r.send(p, applied)
}

// adds reports whether the remote side gets a path that it does not have.
func (r *run) adds(list []changeEntry) bool {
	return slices.ContainsFunc(list, func(c changeEntry) bool {
		_, known := find(r.remote, c.Entry.Path)
		return !known
	}) || slices.ContainsFunc(r.inputs, func(input record) bool {
		_, known := find(r.answer.Inputs, input.Path)
		return !known
	})
}

// outputPlan makes the outputs here equal to the remote ones.
type outputPlan struct {
	write  []changeEntry
	remove []string
}

func (r *run) planOutputs(final Entries) outputPlan {
	p := outputPlan{}
	present := paths{}
	for _, root := range r.request.Outputs {
		_, other := find(r.answer.Outputs, root)
		_, common := find(r.remote, root)
		if other || common {
			present[root] = true
		}
	}
	deleted := pathsOf(r.answer.Deleted)
	here := r.outputs.entries()
	for _, e := range r.answer.Outputs {
		if _, source := find(final, e.Path); source {
			continue
		}
		have, exists := find(here, e.Path)
		// Directories above an output only have to exist.
		if exists && (have.same(e) || !present.cover(e.Path)) {
			continue
		}
		p.write = append(p.write, changeEntry{Entry: e, Content: e.Kind == File && (!exists || have.Kind != File || have.Digest != e.Digest)})
	}
	for _, e := range here {
		_, there := find(r.answer.Outputs, e.Path)
		_, source := find(r.remote, e.Path)
		if !there && !source && (present.cover(e.Path) || deleted.cover(e.Path)) {
			p.remove = append(p.remove, e.Path)
		}
	}
	return p
}

// fetch receives the content of everything that changes here or is kept aside.
// It returns the source files that changed or disappeared in the meantime.
func (r *run) fetch(box *inbox, p plan, outputs outputPlan) (Entries, map[string]bool, error) {
	ask := fetch{}
	for _, c := range p.toLocal {
		if c.Content {
			ask.Paths = append(ask.Paths, c.Entry.Path)
		}
	}
	applied := len(ask.Paths)
	for _, c := range p.kept {
		if !c.deleted && c.remote.Kind == File {
			ask.Paths = append(ask.Paths, c.remote.Path)
		}
	}
	for _, c := range outputs.write {
		if c.Content {
			ask.Paths = append(ask.Paths, c.Entry.Path)
		}
	}
	if err := r.stream.Send(ask); err != nil {
		return nil, nil, err
	}
	if len(ask.Paths) == 0 {
		return nil, nil, nil
	}
	if err := r.stream.Flush(); err != nil {
		return nil, nil, err
	}
	changed, gone := Entries{}, map[string]bool{}
	for i, path := range ask.Paths {
		entry, exists, err := box.receiveFile(r.stream, path, false)
		if err = errors.Join(err, box.failed); err != nil {
			return nil, nil, err
		}
		// Kept files and outputs are not part of the common state.
		if i >= applied {
			continue
		}
		if !exists {
			gone[path] = true
		} else if old, _ := find(r.remote, path); !entry.same(old) {
			changed = append(changed, entry)
		}
	}
	slices.SortFunc(changed, byPath)
	return changed, gone, nil
}

// applyHere changes the folder. A file that was edited after the scan stays, and
// the remote version is kept aside.
func (r *run) applyHere(p plan, outputs outputPlan, box *inbox, gone map[string]bool) (*applier, error) {
	seen := sortRecords(append(slices.Clone(r.seen), r.outputs...))
	a := newApplier(r.Folder, seen, false)
	for _, c := range p.kept {
		if err := r.keep(c, box); err != nil {
			return nil, err
		}
	}
	if len(p.toLocal)+len(p.removeLocal) > 0 {
		next := r.kept
		next.Writing, next.Removing = nil, p.removeLocal
		for _, c := range p.toLocal {
			if e, found := find(p.final, c.Entry.Path); found {
				next.Writing = append(next.Writing, e)
			}
		}
		if err := next.save(r.file, false); err != nil {
			return nil, err
		}
	}
	err := r.change(a, p, outputs, box, gone)
	return a, errors.Join(err, a.finish())
}

func (r *run) change(a *applier, p plan, outputs outputPlan, box *inbox, gone map[string]bool) error {
	failed := func(path string, err error) error { return &PathError{Path: path, Err: err} }
	left := []string{}
	for _, path := range order(p.removeLocal) {
		if err := a.remove(path, false); errors.Is(err, errChanged) {
			r.result.Kept = append(r.result.Kept, Kept{Path: path})
		} else if err != nil {
			return failed(path, err)
		} else if old, _ := find(r.base, path); old.Kind != Directory {
			r.result.Received++
		}
	}
	for _, c := range p.toLocal {
		path := c.Entry.Path
		if gone[path] {
			continue
		}
		e, found := find(p.final, path)
		if !found {
			continue
		}
		if err := a.write(e, box.files[path].file, false); errors.Is(err, errChanged) {
			if err := r.keep(conflict{remote: e}, box); err != nil {
				return err
			}
		} else if errors.Is(err, errName) {
			left = append(left, path)
		} else if err != nil {
			return failed(path, err)
		} else if old, _ := r.seen.find(path); e.Kind != Directory && !old.sameContent(e) {
			r.result.Received++
		}
	}
	r.left, r.result.Left = left, slices.Clone(left)
	changed := map[string]bool{}
	note := func(path string) {
		for _, root := range r.request.Outputs {
			if within(path, root) {
				changed[root] = true
			}
		}
	}
	for _, path := range order(outputs.remove) {
		if err := a.removeAnyway(path); err != nil {
			return failed(path, err)
		}
		note(path)
	}
	for _, c := range outputs.write {
		got, received := box.files[c.Entry.Path]
		if c.Content && !received {
			continue
		}
		if received {
			c.Entry = got.entry
		}
		if err := a.write(c.Entry, got.file, true); errors.Is(err, errName) {
			r.result.Left = append(r.result.Left, c.Entry.Path)
			continue
		} else if err != nil {
			return failed(c.Entry.Path, err)
		}
		note(c.Entry.Path)
	}
	for _, root := range r.request.Outputs {
		if changed[root] {
			r.result.Outputs = append(r.result.Outputs, root)
		}
	}
	return nil
}

// keep saves the remote version of a path outside the folder.
func (r *run) keep(c conflict, box *inbox) error {
	version := c.remote
	if c.deleted {
		version = Entry{}
	}
	if slices.ContainsFunc(r.request.Kept, func(k Kept) bool { return k.Path == c.remote.Path && k.version.sameContent(version) }) {
		return nil
	}
	if c.deleted {
		r.result.Kept = append(r.result.Kept, Kept{Path: c.remote.Path})
		return nil
	}
	if c.remote.Kind == Directory {
		return nil
	}
	if r.Kept == "" {
		return errors.New("no place for kept files")
	}
	path := filepath.FromSlash(c.remote.Path)
	// Two names can be the same one on this file system.
	if r.keptIn == "" || exists(filepath.Join(r.keptIn, path)) {
		name := make([]byte, 4)
		// Read never fails.
		_, _ = rand.Read(name)
		r.keptIn = filepath.Join(r.Kept, hex.EncodeToString(name))
	}
	target := filepath.Join(r.keptIn, path)
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}
	if c.remote.Kind == Link {
		if err := os.Symlink(c.remote.Target, target); err != nil {
			return err
		}
	} else {
		got, received := box.files[c.remote.Path]
		if !received {
			// It was deleted there before its content could be read.
			r.result.Kept = append(r.result.Kept, Kept{Path: c.remote.Path})
			return nil
		}
		if err := install(got.file, target, 0600, modified(got.entry)); err != nil {
			return err
		}
		version = got.entry
	}
	r.result.Kept = append(r.result.Kept, Kept{Path: c.remote.Path, Saved: target, version: version})
	return nil
}

// send makes the remote copy equal and remembers the common state.
func (r *run) send(p plan, a *applier) error {
	message := push{Write: p.toRemote, Remove: p.removeRemote, Left: r.left}
	whole := paths{}
	for _, path := range p.removeRemote {
		if old, _ := find(r.remote, path); old.Kind == Directory && !whole.cover(path) && a.spelling.of(path) != path {
			whole[path], message.Whole = true, append(message.Whole, path)
		}
	}
	r.planInputs(&message, p.final)
	if err := r.stream.Send(message); err != nil {
		return err
	}
	sent, gone := Entries{}, map[string]bool{}
	for _, c := range message.Write {
		if old, _ := find(r.remote, c.Entry.Path); c.Entry.Kind != Directory && !old.sameContent(c.Entry) {
			r.result.Sent++
		}
	}
	for i, c := range slices.Concat(message.Write, message.Inputs) {
		if !c.Content {
			continue
		}
		entry, exists, err := r.stream.sendFile(r.Folder, c.Entry)
		if err != nil {
			return err
		}
		if i >= len(message.Write) {
			continue
		}
		if !exists {
			gone[entry.Path] = true
		} else if !entry.same(c.Entry) {
			sent = append(sent, entry)
		}
	}
	if r.Last != nil {
		r.Last()
	}
	if err := r.stream.Flush(); err != nil {
		return err
	}
	if r.Settled != nil {
		other := maps.Clone(gone)
		for _, e := range sent {
			other[e.Path] = true
		}
		written := a.records()
		r.Settled(Files{lists: []records{written, r.seen}, written: written, other: other})
	}
	var result done
	if err := r.stream.Receive(&result); err != nil {
		return err
	}
	if result.Failure != nil {
		return result.Failure.err()
	}
	for _, path := range result.Busy {
		gone[path] = true
	}
	return r.remember(settleSent(p.final, r.base, sent, gone), result.State, a)
}

// planInputs sends the inputs that differ and removes earlier ones.
func (r *run) planInputs(message *push, final Entries) {
	sent, inputs, declared := paths{}, pathsOf(r.request.Inputs), pathsOf(r.request.Declared)
	// The directories above a declared input belong to it.
	above := paths{}
	for path := range declared {
		for p := parent(path); p != ""; p = parent(p) {
			above[p] = true
		}
	}
	for _, e := range r.inputs.entries() {
		have, exists := find(r.answer.Inputs, e.Path)
		sent[e.Path], message.Sent = true, append(message.Sent, e.Path)
		if !exists || !have.same(e) {
			message.Inputs = append(message.Inputs, changeEntry{Entry: e, Content: needsContent(&have, &e)})
			if e.Kind != Directory && !have.sameContent(e) {
				r.result.Sent++
			}
		}
	}
	for _, path := range r.answer.Sent {
		if sent[path] {
			continue
		}
		if _, source := find(final, path); source {
			continue
		}
		if (declared.cover(path) || above[path]) && !inputs.cover(path) {
			message.Sent = append(message.Sent, path)
			continue
		}
		message.RemoveInputs = append(message.RemoveInputs, path)
	}
	slices.Sort(message.Sent)
}

func (r *run) remember(final Entries, name string, a *applier) error {
	if name == r.kept.State && r.reads == 0 && len(a.applied)+len(r.request.Inputs)+len(r.request.Outputs) == 0 && len(r.kept.Writing)+len(r.kept.Removing) == 0 {
		return nil
	}
	applied := a.records()
	next := stored{Base: final.records(applied, r.seen), Extra: r.kept.Extra, State: name}
	if final.identity() != name {
		// The next exchange asks the remote side for the common state.
		next.State = ""
	}
	if len(r.request.Inputs)+len(r.request.Outputs) > 0 {
		next.Extra = next.Extra.merged(pathsOf(r.request.Inputs, r.request.Outputs), slices.Concat(r.inputs, r.outputs))
		next.Extra = next.Extra.merged(nil, applied.without(final))
	}
	if err := next.save(r.file, false); err != nil {
		return fmt.Errorf("remember the exchange: %w", err)
	}
	return nil
}
