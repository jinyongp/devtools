package gitsync

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/wire"
)

// Local is a folder here whose repositories are kept equal in a remote copy.
type Local struct {
	Folder string
	// Private holds what is remembered about one remote copy, and Lock is the
	// file there that the exchange of the files holds meanwhile.
	Private, Lock string
	// Remote names the other side in saved references.
	Remote string
	// Index is the file that Git gave to the hook that started this process, ""
	// outside a hook. A hook has to see and change that one.
	Index string
	// Excluded tells which tracked files are not sent.
	Excluded func(path string) bool
	// Waiting is called with a lock that another Git command holds here, or with
	// "" when another exchange runs on the other side.
	Waiting func(lock string)
	// Settled returns the files once those of the other side are in place here
	// and the ones from here were sent.
	Settled func(ctx context.Context) (foldersync.Files, error)
}

// Result tells what an exchange did besides making both sides equal.
type Result struct {
	// MissingHere and MissingThere tell why the Git state stayed out.
	MissingHere, MissingThere string
	// Updated are references that changed here.
	Updated []Reference
	// Saved are values of the other side that changed on both sides.
	Saved []Saved
	// HeadKept lists repositories whose current branch stayed, and IndexKept
	// those whose staged files stayed, because they changed here, too.
	HeadKept, IndexKept []string
	// StayedThere lists repositories that commands made there and that have no
	// place here. Their files are here.
	StayedThere []string
	// LeftThere are references that the remote file system cannot hold, and
	// LeftHere those that cannot exist here.
	LeftThere, LeftHere []Reference
}

// Reference is a branch, tag or other reference of the repository at Root.
type Reference struct{ Root, Name string }

// Saved is a remote value that is now under another name here.
type Saved struct {
	Reference
	As string
}

// Exchange reads the repositories that the scan of the files finds and then
// exchanges them.
type Exchange struct {
	Local
	ctx   context.Context
	store store

	find func() (*git, error)
	mu   sync.Mutex
	// missing tells why there is no Git here.
	missing Missing
	items   []*item
	result  Result
}

// item is a repository of the folder here.
type item struct {
	*repository
	root  string
	setup setup
	now   state
	// staged belongs to now, and baseStaged to base.
	staged, baseStaged *index
	// base is the state that both sides had, nil when it is not known.
	base *state
	// knownSetup names the settings that the other side has, and knownShallow is
	// the list in them.
	knownSetup   string
	knownShallow []byte
	// copied is the Git directory of the copy.
	copied string
	// left are references that stay out of the common state.
	left []string
	// large names the large files behind the sent objects.
	large map[string]bool
	// lacking and resend are set when objects were missing here or there. The
	// other side then sends all of them.
	lacking, resend bool
}

// Begin starts an exchange. ctx ends with the exchange.
func (l Local) Begin(ctx context.Context) *Exchange {
	return &Exchange{Local: l, ctx: ctx, store: store{filepath.Join(l.Private, "git")}, find: sync.OnceValues(func() (*git, error) { return findGit(ctx, nil) })}
}

// Open reads the repository at a root in the folder. It is the Open function of
// the rules for the files.
func (x *Exchange) Open(root string) (foldersync.Repository, []string, error) {
	folder := filepath.Join(x.Folder, filepath.FromSlash(root))
	patterns := foldersync.Repository{Root: root, IgnoreCase: runtime.GOOS == "darwin" || runtime.GOOS == "windows"}
	directory, valid := directoryOf(folder)
	if !valid {
		return patterns, nil, nil
	}
	g, err := x.find()
	if missing := Missing(""); errors.As(err, &missing) {
		x.mu.Lock()
		x.missing = missing
		x.mu.Unlock()
	} else if err != nil {
		return patterns, nil, err
	}
	i := &item{root: root}
	if i.repository, err = open(x.ctx, g, folder, directory); err != nil {
		return patterns, nil, err
	}
	i.owner, i.waiting = x.Lock, x.Waiting
	if x.Index != "" {
		// Git names it relative to the top of its working tree.
		name := x.Index
		if !filepath.IsAbs(name) {
			name = filepath.Join(folder, name)
		}
		given, err := os.Stat(filepath.Dir(name))
		if own, ownErr := os.Stat(i.directory); err == nil && ownErr == nil && os.SameFile(given, own) {
			i.index = name
		}
	}
	i.tidy()
	var setupErr error
	wait := sync.WaitGroup{}
	wait.Go(func() { i.setup, patterns, setupErr = i.repository.setup(x.ctx) })
	if g == nil {
		i.staged, err = i.repository.staged(x.ctx)
	} else {
		i.now, i.staged, err = i.read(x.ctx)
	}
	wait.Wait()
	if err = firstError(err, setupErr); err != nil {
		return patterns, nil, err
	}
	patterns.Root = root
	if g != nil {
		x.mu.Lock()
		x.items = append(x.items, i)
		x.mu.Unlock()
	}
	return patterns, i.managed(), nil
}

// managed lists the files that Git manages.
func (i *item) managed() []string {
	list := make([]string, 0, len(i.staged.entries))
	for at := range i.staged.entries {
		if path := i.staged.entries[at].Path; at == 0 || path != i.staged.entries[at-1].Path {
			list = append(list, path)
		}
	}
	return list
}

// prepare completes the items after all were found.
func (x *Exchange) prepare() {
	slices.SortFunc(x.items, func(a, b *item) int { return strings.Compare(a.root, b.root) })
	wait := sync.WaitGroup{}
	for at, i := range x.items {
		i.copied = joined(i.root, ".git")
		// The repository of a submodule is below the one around it.
		for _, outer := range slices.Backward(x.items[:at]) {
			if !strings.HasPrefix(i.root, outer.root) {
				continue
			}
			if inside, err := filepath.Rel(outer.directory, i.directory); err == nil && filepath.IsLocal(inside) && inside != "." {
				i.copied = outer.copied + "/" + filepath.ToSlash(inside)
				break
			}
		}
		wait.Go(func() {
			if x.Excluded != nil {
				for at := range i.staged.entries {
					if e := &i.staged.entries[at]; e.Stage == 0 && e.Flags&flagSkipWorktree == 0 && e.Mode != modeGitlink && x.Excluded(joined(i.root, e.Path)) {
						i.setup.Hidden = append(i.setup.Hidden, e.Path)
					}
				}
			}
			known := x.store.load(i.root)
			if known == nil || known.Directory != i.copied {
				return
			}
			i.knownSetup, i.knownShallow = known.Setup, known.Shallow
			if known.State.Index == i.now.Index {
				i.base, i.baseStaged = &known.State, i.staged
			} else if staged, err := x.store.staged(known, i.format); err == nil {
				i.base, i.baseStaged = &known.State, staged
			}
		})
	}
	wait.Wait()
}

// Run exchanges the repositories that Open found.
func (x *Exchange) Run(connection io.ReadWriter) (Result, error) {
	s := wire.New(connection)
	if x.missing != "" {
		x.result.MissingHere = string(x.missing)
		return x.result, errors.Join(s.Send(step{}), s.Flush())
	}
	if len(x.items) == 0 {
		// The copy can still have repositories that are gone here.
		_, err := x.finish(s)
		return x.result, err
	}
	x.store.clean()
	x.prepare()
	pending := x.items
	for rounds := 0; len(pending) > 0; rounds++ {
		if rounds > 20 {
			return x.result, errors.New("Git on the remote side does not stop changing")
		}
		rejected, err := x.offer(s, pending)
		if err != nil || x.result.MissingThere != "" {
			return x.result, err
		}
		if pending = rejected; len(pending) > 0 {
			continue
		}
		if pending, err = x.finish(s); err != nil {
			return x.result, err
		}
	}
	return x.result, nil
}

// offer sends the changes of the items and merges those of the other side. It
// returns the items to offer again.
func (x *Exchange) offer(s *wire.Stream, items []*item) ([]*item, error) {
	message := offer{}
	packs := make([]selection, len(items))
	for at, i := range items {
		ask, pack, err := x.request(i)
		if err != nil {
			return nil, err
		}
		message.Repositories, packs[at] = append(message.Repositories, ask), pack
	}
	if err := s.Send(step{Offer: &message}); err != nil {
		return nil, err
	}
	for at, i := range items {
		if message.Repositories[at].Pack {
			if err := i.sendPack(x.ctx, s, packs[at], i.setup.Partial); err != nil {
				return nil, errors.Join(err, s.Flush())
			}
		}
	}
	if err := s.Flush(); err != nil {
		return nil, err
	}
	var answers reply
	for {
		answers = reply{}
		if err := s.Receive(&answers); err != nil {
			return nil, err
		}
		if !answers.Waiting {
			break
		}
		if x.Waiting != nil {
			x.Waiting("")
		}
	}
	if answers.Failure != "" {
		return nil, &RemoteError{answers.Failure}
	}
	if x.result.MissingThere = answers.Missing; answers.Missing != "" {
		return nil, nil
	}
	if len(answers.Answers) != len(items) {
		return nil, errors.New("the remote side sent an invalid answer")
	}
	rejected := []*item{}
	for at, a := range answers.Answers {
		i := items[at]
		if a.Pack {
			if err := i.receivePack(x.ctx, s, i.setup.Partial); err != nil {
				return nil, err
			}
		}
		if err := i.receiveLarge(s, a.Large); err != nil {
			return nil, err
		}
		if !a.Taken {
			rejected = append(rejected, i)
			if err := x.take(i, a); err != nil {
				return nil, err
			}
		}
	}
	return rejected, nil
}

// RemoteError is a failure on the other side.
type RemoteError struct{ Message string }

func (e *RemoteError) Error() string { return e.Message }

// request compares an item with the common state.
func (x *Exchange) request(i *item) (request, selection, error) {
	ask := request{Root: i.root, Directory: i.copied, Partial: i.setup.Partial, Whole: i.lacking}
	base, staged := state{}, &index{}
	if i.base != nil {
		base, staged = *i.base, i.baseStaged
		ask.Base = base.name()
	}
	if i.base == nil || i.knownSetup != i.setup.name() {
		ask.Setup = &i.setup
	}
	target := i.now.without(i.left)
	ask.Change = base.changeTo(target, staged, i.staged)
	pack := wanted(base, target)
	// The other side can lack commits below those that were the last ones.
	whole := i.resend || i.base != nil && !bytes.Equal(i.setup.file(shallowName), i.knownShallow)
	if whole {
		pack = wanted(state{}, target)
	} else if i.base != nil && ask.Change.empty() {
		return ask, selection{}, nil
	}
	if i.base == nil || whole {
		pack.addStaged(i.staged, i.format)
	} else if ask.Change.Index != nil {
		pack.addChange(ask.Change.Index, i.format)
		for at := range staged.entries {
			if e := &staged.entries[at]; len(pack.want) > 0 && pack.want[textID(e.ID)] {
				delete(pack.want, textID(e.ID))
			}
		}
	}
	roots := base.roots()
	if len(pack.want) == 0 && len(roots) == 0 {
		ask.Pack = !pack.empty()
		return ask, pack, x.behind(i, pack)
	}
	// Names in the files of an operation need not be objects, and Git removes
	// objects that nothing refers to any more.
	all := maps.Clone(pack.want)
	maps.Copy(all, roots)
	present, err := i.present(x.ctx, all)
	if err != nil {
		return ask, pack, err
	}
	gone := func(id string, _ bool) bool { return !present[id] }
	maps.DeleteFunc(pack.want, gone)
	maps.DeleteFunc(pack.have, gone)
	for id := range roots {
		if !present[id] {
			ask.Missing = append(ask.Missing, id)
		}
	}
	for name, value := range ask.Change.Refs {
		if value != "" && !strings.HasPrefix(value, symbolic) && !present[value] {
			// A damaged reference does not exist for the other side.
			delete(ask.Change.Refs, name)
			i.left = append(i.left, name)
		}
	}
	ask.Pack = !pack.empty()
	return ask, pack, x.behind(i, pack)
}

// behind notes the large files behind a pack. Git LFS there can get those of
// commits that a server has.
func (x *Exchange) behind(i *item, pack selection) error {
	pack.have = maps.Clone(pack.have)
	for name, value := range i.now.Refs {
		if strings.HasPrefix(name, "refs/remotes/") && !strings.HasPrefix(value, symbolic) && !slices.Contains(i.left, name) {
			pack.have[value] = true
		}
	}
	names, err := i.pointers(x.ctx, pack, func(path string) bool { return x.Excluded != nil && x.Excluded(joined(i.root, path)) })
	if i.large == nil {
		i.large = map[string]bool{}
	}
	for _, name := range names {
		i.large[name] = true
	}
	return err
}

// without leaves references out of a state.
func (s state) without(names []string) state {
	if len(names) > 0 {
		s.Refs = maps.Clone(s.Refs)
		for _, name := range names {
			delete(s.Refs, name)
		}
	}
	return s
}

// take merges what changed on the other side into the repository here.
func (x *Exchange) take(i *item, a answer) error {
	if a.Absent {
		i.base, i.baseStaged, i.knownSetup, i.knownShallow = nil, nil, "", nil
		return nil
	}
	base, staged := i.base, i.baseStaged
	if a.Base != nil {
		base, staged = a.Base, &index{entries: a.Staged}
		i.knownSetup = ""
	}
	if base == nil {
		return errors.New("the remote side sent an invalid answer")
	}
	if err := a.Change.check(i.format); err != nil {
		return err
	}
	if err := i.shorten(x.ctx, a.Shallow); err != nil {
		return err
	}
	if !i.complete(x.ctx, a.Change.roots(), i.setup.Partial) {
		return i.incomplete(&i.lacking)
	}
	i.lacking = false
	there, thereStaged := base.with(a.Change, staged)
	if _, err := x.Settled(x.ctx); err != nil {
		return err
	}
	for {
		err := x.merge(i, *base, staged, there, thereStaged)
		if errors.Is(err, errMoved) {
			continue
		}
		if err != nil {
			return err
		}
		i.base, i.baseStaged = &there, thereStaged
		return nil
	}
}

// incomplete asks once for all objects.
func (i *item) incomplete(all *bool) error {
	if *all {
		return fmt.Errorf("objects are missing in the Git repository %s", cmp.Or(i.root, "."))
	}
	*all = true
	return nil
}

// shorten takes over where the history ends after a shallow fetch there.
func (i *item) shorten(ctx context.Context, there []byte) error {
	known := map[string]bool{}
	for id := range strings.FieldsSeq(string(i.setup.file(shallowName))) {
		known[id] = true
	}
	added := []string{}
	for id := range strings.FieldsSeq(string(there)) {
		if known[id] || !i.isID(id) {
			continue
		}
		output, err := i.run(ctx, nil, "cat-file", "commit", id)
		if err != nil {
			continue
		}
		parents := map[string]bool{}
		for line := range strings.Lines(string(output)) {
			parent, found := strings.CutPrefix(line, "parent ")
			if line == "\n" {
				break
			}
			if found {
				parents[strings.TrimSpace(parent)] = true
			}
		}
		if present, err := i.present(ctx, parents); err != nil {
			return err
		} else if len(present) < len(parents) {
			added = append(added, id)
		}
	}
	if len(added) == 0 {
		return nil
	}
	path := filepath.Join(i.common, shallowName)
	release, err := i.lock(ctx, path)
	if err != nil {
		return err
	}
	defer release()
	now, err := readFile(path)
	if err != nil {
		return err
	}
	now = append(now, strings.Join(added, "\n")+"\n"...)
	if err := i.replace(path, now); err != nil {
		return err
	}
	i.setup.set(shallowName, now)
	if bytes.Equal(now, there) {
		i.knownShallow = now
	}
	return nil
}

// merge applies the changes under Git's lock for the index, which most commands
// also take.
func (x *Exchange) merge(i *item, base state, baseStaged *index, there state, thereStaged *index) (err error) {
	release, err := i.lock(x.ctx, i.index)
	if err != nil {
		return err
	}
	defer release()
	if i.now, i.staged, err = i.read(x.ctx); err != nil {
		return err
	}
	blocked := i.openElsewhere(x.ctx)
	p := merge(base, i.now, there, i.enabled("core.ignorecase"), func(name string) bool { return blocked[name] })
	reason := "devtools: " + x.Remote
	left, err := i.updateRefs(x.ctx, p.refs, reason)
	if err != nil {
		return err
	}
	for _, u := range p.refs {
		if !slices.Contains(left, u.Name) {
			x.result.Updated = append(x.result.Updated, Reference{i.root, u.Name})
		} else if u.New != "" && lasting(u.Name) {
			p.saved = append(p.saved, u)
		}
	}
	if p.head != "" {
		branch, attached := strings.CutPrefix(p.head, symbolic)
		if attached && slices.Contains(left, branch) {
			p.head, p.headKept = "", true
		} else if err := i.updateHead(x.ctx, i.now.Head, p.head, there.Moved, reason); err != nil {
			return err
		}
	}
	if p.newStash {
		if err := i.updateStash(x.ctx, i.now.Stash, p.stash); err != nil {
			return err
		}
	}
	if p.operation {
		if err := i.updateOperation(x.ctx, i.now.Operation, there.Operation); err != nil {
			return err
		}
	}
	if p.index {
		next := i.staged.with(baseStaged.changeTo(thereStaged))
		if err := i.writeIndex(next); err != nil {
			return err
		}
	}
	release()
	if p.headKept && !slices.Contains(x.result.HeadKept, i.root) {
		x.result.HeadKept = append(x.result.HeadKept, i.root)
	}
	if p.indexKept && !slices.Contains(x.result.IndexKept, i.root) {
		x.result.IndexKept = append(x.result.IndexKept, i.root)
	}
	if err := x.save(i, p.saved); err != nil {
		return err
	}
	i.now, i.staged, err = i.read(x.ctx)
	return err
}

var notInReference = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// save keeps values of the other side under names of their own.
func (x *Exchange) save(i *item, list []update) error {
	if len(list) == 0 {
		return nil
	}
	existing, err := i.saved(x.ctx)
	if err != nil {
		return err
	}
	names := newSpellings(i.enabled("core.ignorecase"), slices.Collect(maps.Keys(existing)))
	for _, u := range list {
		// Nothing is lost when the branch here already contains the commit.
		branch := strings.HasPrefix(u.Name, "refs/heads/") || u.Name == "HEAD"
		if branch && u.Old != "" && i.contains(x.ctx, u.Old, u.New) {
			continue
		}
		prefix := ownRefs + strings.Trim(notInReference.ReplaceAllString(x.Remote, "-"), "-")
		for attempt := 1; ; attempt++ {
			name := prefix
			if attempt > 1 {
				name += fmt.Sprintf("-%d", attempt)
			}
			name += "/" + strings.TrimPrefix(u.Name, "refs/")
			old := existing[name]
			if old != u.New {
				if old == "" && !names.free(name) || old != "" && !(branch && i.contains(x.ctx, u.New, old)) {
					continue
				}
				left, err := i.updateRefs(x.ctx, []update{{Name: name, Old: old, New: u.New}}, "devtools: "+x.Remote)
				if err != nil {
					return err
				}
				if len(left) > 0 {
					x.result.LeftHere = append(x.result.LeftHere, Reference{i.root, u.Name})
					break
				}
				existing[name] = u.New
				names.change(name, true)
			}
			x.result.Saved = append(x.result.Saved, Saved{Reference{i.root, u.Name}, name})
			break
		}
	}
	return nil
}

func (r *repository) saved(ctx context.Context) (map[string]string, error) {
	output, err := r.run(ctx, nil, "for-each-ref", "--format=%(objectname) %(refname)", ownRefs)
	if err != nil {
		return nil, err
	}
	found := map[string]string{}
	for line := range strings.Lines(string(output)) {
		id, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		found[name] = id
	}
	return found, nil
}

// contains reports whether a commit is part of the history of another one.
func (r *repository) contains(ctx context.Context, commit, part string) bool {
	_, err := r.run(ctx, nil, "merge-base", "--is-ancestor", part, commit)
	return err == nil
}

// openElsewhere returns the branches that other working trees use. Moving one
// would make its files look changed there.
func (r *repository) openElsewhere(ctx context.Context) map[string]bool {
	found := map[string]bool{}
	directories := []string{r.common}
	if entries, err := os.ReadDir(filepath.Join(r.common, "worktrees")); err == nil {
		for _, entry := range entries {
			directories = append(directories, filepath.Join(r.common, "worktrees", entry.Name()))
		}
	}
	own, _ := os.Stat(r.directory)
	for _, directory := range directories {
		if info, err := os.Stat(directory); err != nil || own != nil && os.SameFile(info, own) {
			continue
		}
		head := ""
		if r.reftable {
			command := r.command(ctx, "symbolic-ref", "--quiet", "HEAD")
			command.Env = append(command.Env, "GIT_DIR="+directory)
			output, _ := run(ctx, command, nil)
			head = strings.TrimSpace(string(output))
		} else if data, err := os.ReadFile(filepath.Join(directory, "HEAD")); err == nil {
			head = strings.TrimSpace(strings.TrimPrefix(string(data), "ref:"))
		}
		found[head] = true
		// A rebase and a bisect leave HEAD without a branch until they end.
		for _, name := range []string{"rebase-merge/head-name", "rebase-apply/head-name", "BISECT_START"} {
			if data, err := os.ReadFile(filepath.Join(directory, filepath.FromSlash(name))); err == nil {
				name := strings.TrimSpace(string(data))
				found[name], found["refs/heads/"+name] = true, true
			}
		}
	}
	return found
}

// finish lets the other side put everything in place and remembers the common
// state. It returns items that changed there in the meantime.
func (x *Exchange) finish(s *wire.Stream) ([]*item, error) {
	files, err := x.Settled(x.ctx)
	if err != nil {
		return nil, err
	}
	message := finish{Dirty: map[string][]string{}, Large: map[string][]large{}}
	for _, i := range x.items {
		if message.Dirty[i.root], err = i.dirty(x.ctx, i.root, i.staged, files); err != nil {
			return nil, err
		}
		message.Roots = append(message.Roots, i.root)
		if list := i.largeThere(files); len(list) > 0 {
			message.Large[i.root] = list
		}
	}
	if err := s.Send(step{Finish: &message}); err != nil {
		return nil, err
	}
	for _, i := range x.items {
		if err := i.sendLarge(s, sentLarge(message.Large[i.root])); err != nil {
			return nil, err
		}
	}
	if err := s.Flush(); err != nil {
		return nil, err
	}
	var done finished
	if err := s.Receive(&done); err != nil {
		return nil, err
	}
	if done.Failure != "" {
		return nil, &RemoteError{done.Failure}
	}
	moved := []*item{}
	for _, i := range x.items {
		if slices.Contains(done.Incomplete, i.root) {
			if err := i.incomplete(&i.resend); err != nil {
				return nil, err
			}
		}
		if slices.Contains(done.Moved, i.root) {
			moved = append(moved, i)
			continue
		}
		for _, name := range done.Left[i.root] {
			x.result.LeftThere = append(x.result.LeftThere, Reference{i.root, name})
		}
		i.left = append(i.left, done.Left[i.root]...)
		common := i.now.without(i.left)
		if common.name() != done.Names[i.root] {
			// The next exchange asks the other side for the common state.
			x.store.forget(i.root)
			continue
		}
		if err := x.remember(i, common); err != nil {
			return nil, err
		}
	}
	x.result.StayedThere = append(x.result.StayedThere, done.Stay...)
	if len(done.Made) > 0 {
		return moved, x.adopt(s, done.Made)
	}
	return moved, nil
}

func (x *Exchange) remember(i *item, common state) error {
	return x.store.save(&remembered{Root: i.root, Directory: i.copied, State: common, Setup: i.setup.name(), Shallow: i.setup.file(shallowName)}, i.staged, i.format)
}
