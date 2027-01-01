package gitsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/wire"
)

// Remote is the copy of the repositories on the remote side.
type Remote struct {
	// Directory is private and belongs to one sending folder. Folder is the copy
	// of that one.
	Directory, Folder string
	// Idle reports that no command runs in the copy, so that a lock there was
	// left behind.
	Idle func() bool
	// Path returns another search path for Git when this process finds none. Only
	// a login can set the one that the user has.
	Path func() string
	// Settled returns the files once they are in place.
	Settled func(ctx context.Context) (foldersync.Files, error)
}

// Tracked lists the files that Git manages in the copy.
func (s *Service) Tracked(repositories []foldersync.Repository) ([]string, error) {
	tracked := []string{}
	for _, item := range repositories {
		known := s.store().load(item.Root)
		if known == nil {
			continue
		}
		staged, err := s.repository(nil, known).staged(s.ctx)
		if errors.Is(err, errIndexForm) {
			g, findErr := s.find()
			if findErr != nil {
				return nil, findErr
			}
			staged, err = s.repository(g, known).staged(s.ctx)
		}
		if err != nil {
			return nil, err
		}
		for i := range staged.entries {
			tracked = append(tracked, joined(item.Root, staged.entries[i].Path))
		}
	}
	return tracked, nil
}

func (r Remote) store() store { return store{filepath.Join(r.Directory, "git")} }

func (r Remote) repository(g *git, known *remembered) *repository {
	c := newRepository(g, filepath.Join(r.Folder, filepath.FromSlash(known.Root)), filepath.Join(r.Folder, filepath.FromSlash(known.Directory)))
	c.copied, c.owner, c.abandoned = true, filepath.Join(r.Directory, "git-lock"), r.Idle
	if known.Format != "" {
		c.format = known.Format
	}
	c.reftable = strings.Contains(known.Initial, "refstorage = reftable")
	return c
}

// copied is a repository of the copy during an exchange.
type copied struct {
	*repository
	// known is nil while there is no copy.
	known *remembered
	// now is the state there. Hidden files are not marked in staged.
	now    state
	staged *index
	ask    request
	// created is the directory of a new repository until it is put in place.
	created string
}

// Service is the remote side of one exchange.
type Service struct {
	Remote
	ctx    context.Context
	find   func() (*git, error)
	stream *wire.Stream
	git    *git
	copies map[string]*copied

	mu sync.Mutex
	// made are repositories that only the copy has.
	made []*item
}

// Begin starts an exchange. ctx ends with it.
func (r Remote) Begin(ctx context.Context) *Service {
	return &Service{Remote: r, ctx: ctx, find: sync.OnceValues(func() (*git, error) { return findGit(ctx, r.Path) }), copies: map[string]*copied{}}
}

// Serve answers the exchange.
func (s *Service) Serve(connection io.ReadWriter) error {
	s.stream = wire.New(connection)
	release, err := s.lock()
	if err != nil {
		return s.refuse(nil, err)
	}
	defer release()
	defer s.store().clean()
	for {
		var message step
		if err := s.stream.Receive(&message); err != nil {
			return err
		}
		switch {
		case message.Offer != nil:
			if more, err := s.answer(*message.Offer); err != nil || !more {
				return err
			}
		case message.Finish != nil:
			if more, err := s.finish(*message.Finish); err != nil || !more {
				return err
			}
		case message.Adopted != nil:
			return s.adopted(message.Adopted)
		default:
			return nil
		}
	}
}

// lock waits for an earlier exchange whose connection broke.
func (s *Service) lock() (func(), error) {
	path := filepath.Join(s.Directory, "git-lock")
	release, free, err := maintenance.TryLockExclusive(s.ctx, path)
	if err != nil || free {
		return release, err
	}
	if err := errors.Join(s.stream.Send(reply{Waiting: true}), s.stream.Flush()); err != nil {
		return nil, err
	}
	return maintenance.LockExclusive(s.ctx, path)
}

// refuse reports an error after it read the packs of an offer.
func (s *Service) refuse(rest []request, cause error) error {
	message := reply{}
	if missing := Missing(""); errors.As(cause, &missing) {
		message.Missing, cause = string(missing), nil
	} else {
		message.Failure = cause.Error()
	}
	if err := s.skip(rest); err != nil {
		return errors.Join(cause, err)
	}
	return errors.Join(cause, s.stream.Send(message), s.stream.Flush())
}

func (s *Service) skip(list []request) error {
	for _, ask := range list {
		if err := skip(s.stream, ask.Pack, 0); err != nil {
			return err
		}
	}
	return nil
}

// answer takes the offers that start from the current state.
func (s *Service) answer(o offer) (more bool, err error) {
	if s.git == nil {
		if s.git, err = s.find(); err != nil {
			return false, s.refuse(o.Repositories, err)
		}
	}
	for _, ask := range o.Repositories {
		if !foldersync.ValidPath(joined(ask.Root, "x")) || !filepath.IsLocal(filepath.FromSlash(ask.Directory)) || !slices.Contains(strings.Split(ask.Directory, "/"), ".git") {
			return false, s.refuse(o.Repositories, fmt.Errorf("the path %q is invalid", ask.Directory))
		}
	}
	list := make([]*copied, len(o.Repositories))
	problems := make([]error, len(list))
	wait := sync.WaitGroup{}
	for at, ask := range o.Repositories {
		wait.Go(func() { list[at], problems[at] = s.open(ask) })
	}
	wait.Wait()
	if err := errors.Join(problems...); err != nil {
		return false, s.refuse(o.Repositories, err)
	}
	message := reply{Answers: make([]answer, len(list))}
	packs := make([]selection, len(list))
	for at, c := range list {
		ask := o.Repositories[at]
		s.copies[ask.Root] = c
		a := &message.Answers[at]
		switch {
		case c.known == nil && ask.Base != "":
			a.Absent = true
		case c.known != nil && c.now.name() != ask.Base:
			if *a, packs[at], err = s.changes(c, ask); err != nil {
				return false, s.refuse(o.Repositories[at:], err)
			}
		default:
			a.Taken = true
			if c.known == nil {
				if err := s.create(c, ask); err != nil {
					return false, s.refuse(o.Repositories[at:], err)
				}
			}
			if ask.Pack {
				if err := c.receivePack(s.ctx, s.stream, ask.Partial); err != nil {
					return false, s.refuse(o.Repositories[at+1:], err)
				}
			}
			continue
		}
		if err := s.skip(o.Repositories[at : at+1]); err != nil {
			return false, err
		}
	}
	if err := s.stream.Send(message); err != nil {
		return false, err
	}
	for at, c := range list {
		if message.Answers[at].Pack {
			if err := c.sendPack(s.ctx, s.stream, packs[at], c.ask.Partial); err != nil {
				return false, errors.Join(err, s.stream.Flush())
			}
		}
		if err := c.sendLarge(s.stream, message.Answers[at].Large); err != nil {
			return false, err
		}
	}
	return true, s.stream.Flush()
}

// open reads the copy of a repository.
func (s *Service) open(ask request) (*copied, error) {
	c := &copied{ask: ask}
	known := s.store().load(ask.Root)
	if known != nil && known.Directory == ask.Directory {
		c.repository = s.repository(s.git, known)
		if _, err := os.Lstat(filepath.Join(c.directory, "HEAD")); err == nil {
			c.known = known
			c.tidy()
			return c, c.refresh(s.ctx)
		}
	}
	c.repository = s.repository(s.git, &remembered{Root: ask.Root, Directory: ask.Directory})
	c.staged = &index{}
	return c, nil
}

// refresh reads the current state.
func (c *copied) refresh(ctx context.Context) (err error) {
	if c.now, c.staged, err = c.read(ctx); err != nil {
		return err
	}
	if len(c.known.Hidden) > 0 {
		plain := &index{entries: slices.Clone(c.staged.entries), undo: c.staged.undo}
		for _, path := range c.known.Hidden {
			if e, found := plain.find(path); found {
				e.Flags &^= flagSkipWorktree
			}
		}
		c.staged, c.now.Index = plain, plain.identity()
	}
	return nil
}

// changes tells what happened to a copy since the common state.
func (s *Service) changes(c *copied, ask request) (answer, selection, error) {
	base := c.known.State
	staged, err := s.store().staged(c.known, c.format)
	if err != nil {
		return answer{}, selection{}, err
	}
	a := answer{Change: base.changeTo(c.now, staged, c.staged)}
	pack := wanted(base, c.now)
	if base.name() != ask.Base {
		a.Base, a.Staged = &base, staged.entries
	}
	if ask.Whole {
		pack = wanted(state{}, c.now)
		pack.addStaged(c.staged, c.format)
	}
	now := c.now.objects()
	for _, id := range ask.Missing {
		if delete(pack.have, id); now[id] {
			pack.want[id] = true
		}
	}
	if a.Shallow, err = readFile(filepath.Join(c.common, shallowName)); err != nil {
		return a, pack, err
	}
	if a.Change.Index != nil {
		pack.addChange(a.Change.Index, c.format)
	}
	all := maps.Clone(pack.want)
	maps.Copy(all, pack.have)
	present, err := c.present(s.ctx, all)
	if err != nil {
		return a, pack, err
	}
	gone := func(id string, _ bool) bool { return !present[id] }
	maps.DeleteFunc(pack.want, gone)
	maps.DeleteFunc(pack.have, gone)
	a.Pack = !pack.empty()
	a.Large, err = c.pointers(s.ctx, pack, nil)
	return a, pack, err
}

// create makes an empty repository outside the folder, so that the exchange of
// the files does not meet it.
func (s *Service) create(c *copied, ask request) error {
	if ask.Setup == nil || ask.Setup.Format != "sha1" && ask.Setup.Format != "sha256" {
		return errors.New("the settings of the repository are missing")
	}
	directory, err := s.store().unfinished()
	if err != nil {
		return err
	}
	c.created, c.format = directory, ask.Setup.Format
	c.directory, c.common, c.index = directory, directory, filepath.Join(directory, "index")
	arguments := []string{"init", "--quiet", "--template="}
	if c.format != "sha1" {
		arguments = append(arguments, "--object-format="+c.format)
	}
	command := c.command(s.ctx, arguments...)
	// A newer Git could prefer another form of storing references.
	command.Env = append(command.Env, "GIT_DEFAULT_REF_FORMAT=files")
	if _, err := run(s.ctx, command, nil); err != nil {
		return err
	}
	initial, err := os.ReadFile(filepath.Join(directory, "config"))
	if err != nil {
		return err
	}
	c.known = &remembered{Root: ask.Root, Directory: ask.Directory, Format: c.format, Initial: string(initial)}
	// The first commit can have missing parents.
	return c.replace(filepath.Join(directory, shallowName), ask.Setup.file(shallowName))
}

// finish puts the offers in place. It reports whether the other side goes on.
func (s *Service) finish(f finish) (more bool, err error) {
	message := finished{Names: map[string]string{}, Left: map[string][]string{}}
	files, err := s.Settled(s.ctx)
	for _, root := range slices.Sorted(maps.Keys(f.Large)) {
		if c := s.copies[root]; c == nil {
			return false, fmt.Errorf("the path %q is invalid", root)
		} else if problem := c.storeLarge(s.stream, f.Large[root], files); err == nil {
			err = problem
		}
	}
	if err == nil {
		err = s.removeOthers(f.Roots)
	}
	for _, root := range slices.Sorted(maps.Keys(s.copies)) {
		if err != nil {
			break
		}
		c := s.copies[root]
		left, applyErr := s.put(c, f.Dirty[root], files)
		if errors.Is(applyErr, errMoved) || errors.Is(applyErr, errIncomplete) {
			message.Moved = append(message.Moved, root)
			if errors.Is(applyErr, errIncomplete) {
				message.Incomplete = append(message.Incomplete, root)
			}
			continue
		}
		err = applyErr
		message.Names[root], message.Left[root] = c.now.name(), left
	}
	packs := []selection{}
	if err == nil && len(message.Moved) == 0 {
		message.Made, packs, message.Stay, err = s.offerMade()
	}
	if err != nil {
		message.Failure, message.Made = err.Error(), nil
	}
	if err := errors.Join(err, s.stream.Send(message)); err != nil {
		return false, errors.Join(err, s.stream.Flush())
	}
	return len(message.Moved)+len(message.Made) > 0, errors.Join(s.sendMade(message.Made, packs), s.stream.Flush())
}

// put brings a copy to the offered state.
func (s *Service) put(c *copied, dirty []string, files foldersync.Files) (left []string, err error) {
	if c.created != "" {
		if err := s.place(c); err != nil {
			return nil, err
		}
	}
	ask := c.ask
	next := *c.known
	if ask.Setup != nil {
		next.Setup, next.Hidden = ask.Setup.name(), ask.Setup.Hidden
	}
	if ask.Setup != nil || !ask.Change.empty() || c.now.torn || s.stage(c, next.Hidden, dirty, files) != nil {
		release, err := c.lock(s.ctx, c.index)
		if err != nil {
			return nil, err
		}
		defer release()
		if ask.Base != "" {
			if err := c.refresh(s.ctx); err != nil {
				return nil, err
			}
			if c.now.name() != ask.Base {
				return nil, errMoved
			}
		}
		if ask.Setup != nil {
			worktree := ""
			if c.directory != filepath.Join(c.folder, ".git") {
				relative, err := filepath.Rel(c.directory, c.folder)
				if err != nil {
					return nil, err
				}
				worktree = filepath.ToSlash(relative)
			}
			if err := ask.Setup.write(c.repository, next.Initial, worktree); err != nil {
				return nil, err
			}
		}
		// A new copy got everything at once.
		if ask.Base != "" && !c.complete(s.ctx, ask.Change.roots(), ask.Partial) {
			return nil, errIncomplete
		}
		if left, err = s.change(c); err != nil {
			return nil, err
		}
		if staged := s.stage(c, next.Hidden, dirty, files); staged != nil {
			if err := c.writeIndex(staged); err != nil {
				return nil, err
			}
		}
		release()
	}
	next.State = c.now
	c.known = &next
	if err := s.store().save(&next, c.staged, c.format); err != nil {
		return nil, err
	}
	// A later round of this exchange starts from here.
	c.ask = request{Root: ask.Root, Directory: ask.Directory, Base: c.now.name(), Partial: ask.Partial}
	if ask.Pack {
		// Git packs many single objects together, in the background.
		_ = c.command(s.ctx, "gc", "--auto", "--quiet").Run()
	}
	return left, nil
}

// place moves a new repository to its directory in the folder.
func (s *Service) place(c *copied) error {
	target := filepath.Join(s.Folder, filepath.FromSlash(c.ask.Directory))
	if err := os.MkdirAll(filepath.Dir(target), 0777); err != nil {
		return err
	}
	if err := s.setAside(target); err != nil {
		return err
	}
	if err := os.Rename(c.created, target); err != nil {
		return err
	}
	c.created, c.directory, c.common, c.index = "", target, target, filepath.Join(target, "index")
	if entry := filepath.Join(c.folder, ".git"); entry != target {
		relative, err := filepath.Rel(c.folder, target)
		if err != nil {
			return err
		}
		if info, err := os.Lstat(entry); err == nil && info.IsDir() {
			if err := s.setAside(entry); err != nil {
				return err
			}
		}
		return replaceFile(entry, []byte("gitdir: "+filepath.ToSlash(relative)+"\n"))
	}
	return nil
}

// setAside keeps a repository that a command made there.
func (s *Service) setAside(path string) error {
	if _, err := os.Lstat(path); err != nil {
		return nil
	}
	aside, err := os.MkdirTemp(s.store().directory, "aside-")
	if err != nil {
		return err
	}
	return os.Rename(path, filepath.Join(aside, "git"))
}

// removeOthers forgets repositories that no longer exist on the other side.
func (s *Service) removeOthers(roots []string) (err error) {
	for _, known := range s.store().all() {
		if slices.Contains(roots, known.Root) {
			continue
		}
		if s.git == nil {
			if s.git, err = s.find(); err != nil {
				return err
			}
		}
		c := &copied{repository: s.repository(s.git, known), known: known}
		if err := c.refresh(s.ctx); err == nil {
			path := c.directory
			// A command can have added something that is nowhere else.
			if c.now.name() != known.State.name() {
				err = s.setAside(path)
			} else {
				err = os.RemoveAll(path)
			}
			if entry := filepath.Join(c.folder, ".git"); err == nil && entry != path {
				if info, statErr := os.Lstat(entry); statErr == nil && !info.IsDir() {
					err = os.Remove(entry)
				}
			}
			if err != nil {
				return err
			}
		}
		s.store().forget(known.Root)
	}
	return nil
}

// change applies everything but the staged files.
func (s *Service) change(c *copied) (left []string, err error) {
	change, reason := c.ask.Change, "devtools"
	updates := []update{}
	names := slices.Collect(maps.Keys(c.now.Refs))
	spelled := newSpellings(strings.Contains(c.known.Initial, "ignorecase = true"), names)
	for _, removed := range []bool{true, false} {
		for _, name := range slices.Sorted(maps.Keys(change.Refs)) {
			value := change.Refs[name]
			if (value == "") != removed {
				continue
			}
			if !removed && c.now.Refs[name] == "" && !spelled.free(name) {
				left = append(left, name)
				continue
			}
			if removed || c.now.Refs[name] == "" {
				spelled.change(name, !removed)
			}
			updates = append(updates, update{Name: name, Old: c.now.Refs[name], New: value})
		}
	}
	more, err := c.updateRefs(s.ctx, updates, reason)
	if left = append(left, more...); err != nil {
		return left, err
	}
	if change.Head != "" {
		if err := c.updateHead(s.ctx, c.now.Head, change.Head, change.Moved, reason); err != nil {
			return left, err
		}
	}
	if change.NewStash || c.now.torn {
		next := c.now.Stash
		if change.NewStash {
			next = change.Stash
		}
		if err := c.updateStash(s.ctx, c.now.Stash, next); err != nil {
			return left, err
		}
	}
	if change.NewOperation {
		if err := c.updateOperation(s.ctx, c.now.Operation, change.Operation); err != nil {
			return left, err
		}
	}
	for _, name := range left {
		delete(change.Refs, name)
	}
	c.now, c.staged = c.now.with(change, c.staged)
	return left, nil
}

// stage returns the index to write, or nil when the current one is right.
func (s *Service) stage(c *copied, hidden, dirty []string, files foldersync.Files) *index {
	next := &index{entries: slices.Clone(c.staged.entries), undo: c.staged.undo}
	for _, path := range hidden {
		if e, found := next.find(path); found {
			e.Flags |= flagSkipWorktree
		}
	}
	c.settle(c.ask.Root, next, dirty, files)
	data, err := readFile(c.index)
	if err == nil && data == nil && len(next.entries) == 0 {
		return nil
	}
	if err == nil && data != nil {
		if now, err := parseIndex(data, c.format); err == nil && slices.Equal(now.entries, next.entries) && bytes.Equal(now.undo, next.undo) {
			return nil
		}
	}
	return next
}
