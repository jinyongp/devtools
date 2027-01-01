package gitsync

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/wire"
)

// A command there can make repositories, such as with "git clone" or "git
// submodule update --init". The scan of the files finds them, and the last
// answer of an exchange brings them here.

// made is a repository that only the copy has.
type made struct {
	Request  request
	Settings []setting
	Large    []string
}

// Open reads the repository at a root that the other side does not list. It is
// the Open function of the remote side for the files.
func (s *Service) Open(root string) (foldersync.Repository, []string, error) {
	unknown := foldersync.Repository{Root: root}
	folder := filepath.Join(s.Folder, filepath.FromSlash(root))
	directory, valid := directoryOf(folder)
	// One that was here before goes away with this exchange.
	if !valid || s.store().load(root) != nil {
		return unknown, nil, nil
	}
	g, err := s.find()
	if missing := Missing(""); errors.As(err, &missing) {
		return unknown, nil, nil
	} else if err != nil {
		return unknown, nil, err
	}
	i, patterns := &item{root: root}, foldersync.Repository{}
	if i.repository, err = open(s.ctx, g, folder, directory); err == nil {
		if i.setup, patterns, err = i.repository.setup(s.ctx); err == nil {
			i.now, i.staged, err = i.read(s.ctx)
		}
	}
	if failure := (*gitFailure)(nil); errors.As(err, &failure) {
		// Only its files come here while Git cannot read it.
		return unknown, nil, nil
	} else if err != nil {
		return unknown, nil, err
	}
	s.mu.Lock()
	s.made = append(s.made, i)
	s.mu.Unlock()
	patterns.Root = root
	return patterns, i.managed(), nil
}

// offerMade describes the repositories that commands made.
func (s *Service) offerMade() (list []made, packs []selection, stay []string, err error) {
	slices.SortFunc(s.made, func(a, b *item) int { return strings.Compare(a.root, b.root) })
	sent := []*item{}
	for _, i := range s.made {
		inside, err := filepath.Rel(s.Folder, i.directory)
		if i.copied = filepath.ToSlash(inside); err != nil || !filepath.IsLocal(inside) || i.common != i.directory {
			// A linked working tree, or one with its directory somewhere else.
			stay = append(stay, i.root)
			continue
		}
		m := made{Request: request{Root: i.root, Directory: i.copied, Setup: &i.setup, Partial: i.setup.Partial, Change: state{}.changeTo(i.now, &index{}, i.staged)}}
		pack := selection{want: i.now.objects()}
		pack.addStaged(i.staged, i.format)
		present, err := i.present(s.ctx, pack.want)
		if err != nil {
			return nil, nil, nil, err
		}
		pack.want, m.Request.Pack = present, len(present) > 0 || pack.staged
		if m.Large, err = i.pointers(s.ctx, pack, nil); err != nil {
			return nil, nil, nil, err
		}
		local, err := i.local(s.ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, item := range local {
			if item.sent() {
				m.Settings = append(m.Settings, item)
			}
		}
		list, packs, sent = append(list, m), append(packs, pack), append(sent, i)
	}
	s.made = sent
	return list, packs, stay, nil
}

func (s *Service) sendMade(list []made, packs []selection) error {
	for at, m := range list {
		if m.Request.Pack {
			if err := s.made[at].sendPack(s.ctx, s.stream, packs[at], m.Request.Partial); err != nil {
				return errors.Join(err, s.stream.Flush())
			}
		}
		if err := s.made[at].sendLarge(s.stream, m.Large); err != nil {
			return err
		}
	}
	return nil
}

// adopted remembers the repositories that the other side has now, too.
func (s *Service) adopted(roots []string) error {
	for _, i := range s.made {
		if !slices.Contains(roots, i.root) {
			continue
		}
		local, err := i.local(s.ctx)
		if err != nil {
			return err
		}
		known := &remembered{Root: i.root, Directory: i.copied, Format: i.format, State: i.now, Initial: initialOf(local)}
		if err := s.store().save(known, i.staged, i.format); err != nil {
			return err
		}
	}
	return nil
}

// initialOf keeps what Git chose for the file system and the form of the
// repository.
func initialOf(local []setting) string {
	text := &strings.Builder{}
	for _, item := range local {
		switch item.Name {
		case "core.repositoryformatversion", "core.filemode", "core.ignorecase", "core.precomposeunicode", "core.symlinks", "core.logallrefupdates",
			"extensions.objectformat", "extensions.refstorage":
			section, key, _ := strings.Cut(item.Name, ".")
			fmt.Fprintf(text, "[%s]\n\t%s = %s\n", section, key, item.Value)
		}
	}
	return text.String()
}

// adopt puts the repositories that commands made there in place here.
func (x *Exchange) adopt(s *wire.Stream, list []made) error {
	adopted := []string{}
	for _, m := range list {
		i, err := x.place(s, m)
		if err != nil {
			return err
		}
		if i == nil {
			x.result.StayedThere = append(x.result.StayedThere, m.Request.Root)
			continue
		}
		x.items = append(x.items, i)
		if err := x.remember(i, i.now); err != nil {
			return err
		}
		adopted = append(adopted, i.root)
	}
	return errors.Join(s.Send(step{Adopted: adopted}), s.Flush())
}

// room finds the place for the Git directory of a new repository. It returns ""
// when something else is there.
func (x *Exchange) room(ask request) (target string, outer *item) {
	folder := x.Folder
	if ask.Root != "" {
		if !foldersync.ValidPath(ask.Root) {
			return "", nil
		}
		for name := range strings.SplitSeq(ask.Root, "/") {
			folder = filepath.Join(folder, name)
			if info, err := os.Lstat(folder); err != nil || !info.IsDir() {
				return "", nil
			}
		}
	}
	target = filepath.Join(folder, ".git")
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if ask.Directory == joined(ask.Root, ".git") {
		return target, nil
	}
	// The repository of a submodule is inside the one around it.
	for _, i := range slices.Backward(x.items) {
		rest, inside := strings.CutPrefix(ask.Directory, i.copied+"/modules/")
		if !inside || !foldersync.ValidPath(rest) || !strings.HasPrefix(ask.Root+"/", joined(i.root, "")) {
			continue
		}
		target = filepath.Join(i.directory, "modules", filepath.FromSlash(rest))
		if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
			return target, i
		}
	}
	return "", nil
}

// place makes one repository. It returns nil when that is not possible here.
func (x *Exchange) place(s *wire.Stream, m made) (*item, error) {
	ask := m.Request
	g, err := x.find()
	target, outer := x.room(ask)
	if missing := Missing(""); target == "" || errors.As(err, &missing) || ask.Setup == nil {
		return nil, skip(s, ask.Pack, len(m.Large))
	}
	if err != nil {
		return nil, err
	}
	temporary, err := x.store.unfinished()
	if err != nil {
		return nil, err
	}
	defer x.store.clean()
	// It gets the usual permissions.
	temporary = filepath.Join(temporary, "git")
	if err := os.Mkdir(temporary, 0777); err != nil {
		return nil, err
	}
	folder := filepath.Join(x.Folder, filepath.FromSlash(ask.Root))
	r := newRepository(g, folder, temporary)
	r.copied, r.owner, r.waiting = true, x.Lock, x.Waiting
	if err := x.fill(r, s, m); err != nil {
		return nil, err
	}
	if outer != nil {
		relative, err := filepath.Rel(target, folder)
		if err == nil {
			err = r.append("[core]\n\tworktree = \"" + quoted.Replace(filepath.ToSlash(relative)) + "\"\n")
		}
		if err != nil {
			return nil, err
		}
	}
	if err := moveDirectory(temporary, target); err != nil {
		return nil, err
	}
	if outer != nil {
		relative, err := filepath.Rel(folder, target)
		if err == nil {
			err = replaceFile(filepath.Join(folder, ".git"), []byte("gitdir: "+filepath.ToSlash(relative)+"\n"))
		}
		if err != nil {
			return nil, err
		}
		if inside, err := filepath.Rel(outer.folder, folder); err == nil {
			// As the command did there. Without it Git takes the submodule for an
			// unused one.
			_ = outer.command(x.ctx, "submodule", "--quiet", "init", "--", filepath.ToSlash(inside)).Run()
		}
	}
	i := &item{root: ask.Root, copied: ask.Directory}
	if i.repository, err = open(x.ctx, g, folder, target); err != nil {
		return nil, err
	}
	i.owner, i.waiting = x.Lock, x.Waiting
	_ = i.command(x.ctx, "update-index", "-q", "--refresh").Run()
	i.now, i.staged, err = i.read(x.ctx)
	return i, err
}

// moveDirectory gives a complete directory its name. Another file system needs a
// copy next to the target first.
func moveDirectory(directory, target string) error {
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0777); err != nil {
		return err
	}
	if os.Rename(directory, target) == nil {
		return nil
	}
	beside := filepath.Join(parent, foldersync.TemporaryName())
	defer os.RemoveAll(beside)
	if err := os.CopyFS(beside, os.DirFS(directory)); err != nil {
		return err
	}
	return os.Rename(beside, target)
}

// append adds text to the settings of a new repository.
func (r *repository) append(text string) error {
	path := filepath.Join(r.common, "config")
	settings, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return replaceFile(path, append(settings, text...))
}

// fill makes the repository in a directory without a name yet.
func (x *Exchange) fill(r *repository, s *wire.Stream, m made) error {
	ask := m.Request
	arguments := []string{"init", "--quiet"}
	if ask.Setup.Format != "sha1" {
		arguments = append(arguments, "--object-format="+ask.Setup.Format)
	}
	if _, err := r.run(x.ctx, nil, arguments...); err != nil {
		return err
	}
	text := &strings.Builder{}
	text.WriteString("[core]\n\tbare = false\n")
	if ask.Partial {
		text.WriteString("\trepositoryformatversion = 1\n")
	}
	for _, item := range m.Settings {
		if item.sent() {
			item.write(text)
		}
	}
	if err := r.append(text.String()); err != nil {
		return err
	}
	for _, name := range sentFiles {
		if data := ask.Setup.file(name); data != nil {
			if err := replaceFile(filepath.Join(r.directory, filepath.FromSlash(name)), data); err != nil {
				return err
			}
		}
	}
	if err := r.configure(x.ctx); err != nil {
		return err
	}
	if ask.Pack {
		if err := r.receivePack(x.ctx, s, ask.Partial); err != nil {
			return err
		}
	}
	if err := r.receiveLarge(s, m.Large); err != nil {
		return err
	}
	if err := ask.Change.check(r.format); err != nil {
		return err
	}
	now, _, err := r.read(x.ctx)
	if err != nil {
		return err
	}
	next, staged := now.with(ask.Change, &index{})
	updates := []update{}
	for _, name := range slices.Sorted(maps.Keys(ask.Change.Refs)) {
		updates = append(updates, update{Name: name, New: ask.Change.Refs[name]})
	}
	reason := "devtools: " + x.Remote
	left, err := r.updateRefs(x.ctx, updates, reason)
	if err != nil {
		return err
	}
	for _, name := range left {
		x.result.LeftHere = append(x.result.LeftHere, Reference{ask.Root, name})
	}
	if next.Head != now.Head {
		if err := r.updateHead(x.ctx, cmp.Or(now.Head, next.Head), next.Head, next.Moved, reason); err != nil {
			return err
		}
	}
	if err := r.updateStash(x.ctx, nil, next.Stash); err != nil {
		return err
	}
	if err := r.updateOperation(x.ctx, nil, next.Operation); err != nil {
		return err
	}
	if len(staged.entries) == 0 {
		return nil
	}
	return r.writeIndex(staged)
}

// skip reads the packs and large files of something that has no place.
func skip(s *wire.Stream, pack bool, large int) error {
	if pack {
		large++
	}
	for range large {
		source := &packReader{stream: s}
		if _, err := io.Copy(io.Discard, source); err != nil && !source.ended {
			return err
		}
	}
	return nil
}
