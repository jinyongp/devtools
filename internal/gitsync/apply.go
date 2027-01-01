package gitsync

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/platformfs"
)

// errMoved reports that somebody changed the repository after it was read.
var errMoved = errors.New("the repository changed in the meantime")

// errIncomplete reports that objects behind the new state are missing.
var errIncomplete = errors.New("objects are missing")

const lockMark = "devtools "

// lock takes one of Git's lock files. It waits for a running Git command.
func (r *repository) lock(ctx context.Context, path string) (func(), error) {
	// The mark tells a later exchange who left the file behind. It is complete
	// before the lock exists, as this process can end at any moment.
	file, err := newFile(r.temporary())
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(lockMark + r.owner)
	if err = firstError(err, file.Close()); err != nil {
		return nil, err
	}
	path += ".lock"
	for waited := false; ; {
		err := platformfs.WhileInUse(func() error {
			err := os.Link(file.Name(), path)
			if err != nil && !errors.Is(err, fs.ErrExist) {
				// Some file systems have no links, and none go to another one.
				err = r.mark(path)
			}
			return err
		})
		if err == nil {
			return sync.OnceFunc(func() { _ = platformfs.Remove(path) }), nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if r.leftBehind(ctx, path) {
			if err := platformfs.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			continue
		}
		if err := r.wait(ctx, path, &waited); err != nil {
			return nil, err
		}
	}
}

// tidy removes what a killed process left behind that had the same owner. The
// caller holds the owner's lock. Nobody else can tell whom the files belong to,
// and Git commands wait for a lock or fail.
func (r *repository) tidy() {
	mark := lockMark + r.owner
	for _, path := range []string{r.index, filepath.Join(r.common, filepath.FromSlash(stashRef)), filepath.Join(r.common, shallowName)} {
		path += ".lock"
		if info, err := os.Lstat(path); err != nil || info.Size() != int64(len(mark)) {
			continue
		}
		if data, err := os.ReadFile(path); err == nil && string(data) == mark {
			_ = platformfs.Remove(path)
		}
	}
	_ = platformfs.Remove(r.temporary())
}

// mark creates a lock file and writes the mark to it.
func (r *repository) mark(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
	if err != nil {
		return err
	}
	_, err = file.WriteString(lockMark + r.owner)
	if err = firstError(err, file.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
}

func (r *repository) wait(ctx context.Context, path string, waited *bool) error {
	if !*waited && r.waiting != nil {
		r.waiting(path)
	}
	*waited = true
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(50 * time.Millisecond):
		return nil
	}
}

// leftBehind reports whether the process that held a lock is gone.
func (r *repository) leftBehind(ctx context.Context, path string) bool {
	if r.abandoned != nil && r.abandoned() {
		return true
	}
	data, err := os.ReadFile(path)
	owner, ours := strings.CutPrefix(string(data), lockMark)
	if err != nil || !ours || owner == "" {
		return false
	}
	if owner == r.owner {
		return true
	}
	if _, err := os.Lstat(owner); err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	release, free, err := maintenance.TryLockExclusive(ctx, owner)
	if err != nil || !free {
		return false
	}
	release()
	return true
}

var lockedFile = regexp.MustCompile(`Unable to create '(.+\.lock)': File exists`)

// alter runs a Git command that changes references. It waits for another one
// that does the same.
func (r *repository) alter(ctx context.Context, environment []string, input []byte, arguments ...string) error {
	for waited := false; ; {
		command := r.command(ctx, arguments...)
		command.Env = append(command.Env, environment...)
		_, err := run(ctx, command, input)
		failure := (*gitFailure)(nil)
		if !errors.As(err, &failure) {
			return err
		}
		path := ""
		if match := lockedFile.FindStringSubmatch(failure.message); match != nil {
			path = match[1]
		} else if r.reftable && (strings.Contains(failure.message, "cannot lock references") || failure.code&0xff == lockedTable) {
			path = filepath.Join(r.common, "reftable", "tables.list.lock")
		} else {
			return err
		}
		if r.leftBehind(ctx, path) {
			if err := platformfs.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		} else if err := r.wait(ctx, path, &waited); err != nil {
			return err
		}
	}
}

// lockedTable is the exit code of commands that do not say why they failed.
const lockedTable = 251

// update changes a reference or HEAD. An empty value means that it is missing.
type update struct{ Name, Old, New string }

// updateRefs changes references and returns those that cannot exist here.
func (r *repository) updateRefs(ctx context.Context, list []update, reason string) (left []string, err error) {
	created := []string{}
	for _, u := range list {
		if u.Old == "" {
			created = append(created, u.Name)
		}
	}
	// Git does not free the name of a directory in the same transaction. Other
	// removals come last, so that no commit is unreachable in between.
	var first, direct, links, last []update
	for _, u := range list {
		switch {
		case u.New == "" && slices.ContainsFunc(created, func(name string) bool { return overlap(name, u.Name) }):
			first = append(first, u)
		case u.New == "":
			last = append(last, u)
		case strings.HasPrefix(u.New, symbolic):
			links = append(links, u)
		default:
			direct = append(direct, u)
		}
	}
	for _, group := range [][]update{first, direct} {
		more, err := r.transact(ctx, group, reason)
		left = append(left, more...)
		if err != nil {
			return left, err
		}
	}
	for _, u := range links {
		if err := r.alter(ctx, nil, nil, "symbolic-ref", "-m", reason, u.Name, strings.TrimPrefix(u.New, symbolic)); err != nil {
			if ctx.Err() != nil {
				return left, err
			}
			left = append(left, u.Name)
		}
	}
	more, err := r.transact(ctx, last, reason)
	return append(left, more...), err
}

// overlap reports whether one name is a directory of the other one.
func overlap(a, b string) bool {
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// transact applies all updates at once, or each alone when Git refuses some.
func (r *repository) transact(ctx context.Context, list []update, reason string) (left []string, err error) {
	if len(list) == 0 {
		return nil, nil
	}
	missing := strings.Repeat("0", 2*idSize(r.format))
	input := &bytes.Buffer{}
	for _, u := range list {
		old := u.Old
		if old == "" {
			old = missing
		}
		switch {
		case strings.HasPrefix(old, symbolic) && u.New == "":
			fmt.Fprintf(input, "delete %s\n", u.Name)
		case strings.HasPrefix(old, symbolic):
			fmt.Fprintf(input, "update %s %s\n", u.Name, u.New)
		case u.New == "":
			fmt.Fprintf(input, "delete %s %s\n", u.Name, old)
		default:
			fmt.Fprintf(input, "update %s %s %s\n", u.Name, u.New, old)
		}
	}
	err = r.alter(ctx, nil, input.Bytes(), "update-ref", "--no-deref", "-m", reason, "--stdin")
	if failure := (*gitFailure)(nil); !errors.As(err, &failure) {
		return nil, err
	}
	if len(list) > 1 {
		for _, u := range list {
			more, err := r.transact(ctx, []update{u}, reason)
			if err != nil {
				return left, err
			}
			left = append(left, more...)
		}
		return left, nil
	}
	now, readErr := r.value(ctx, list[0].Name)
	if readErr != nil {
		return nil, readErr
	}
	if now != list[0].Old {
		return nil, errMoved
	}
	return []string{list[0].Name}, nil
}

// value reads one reference.
func (r *repository) value(ctx context.Context, name string) (string, error) {
	output, err := r.run(ctx, nil, "for-each-ref", "--format=%(objectname)%00%(symref)%00%(refname)", name)
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(output)) {
		fields := strings.SplitN(strings.TrimSuffix(line, "\n"), "\x00", 3)
		if len(fields) != 3 || fields[2] != name {
			continue
		}
		if fields[1] != "" {
			return symbolic + fields[1], nil
		}
		return fields[0], nil
	}
	return "", nil
}

// updateHead moves HEAD as a switch does, so that "git switch -" leads back.
func (r *repository) updateHead(ctx context.Context, old, next string, m moved, reason string) error {
	short := func(head string) string {
		branch, attached := strings.CutPrefix(head, symbolic)
		if !attached {
			return head
		}
		return strings.TrimPrefix(branch, "refs/heads/")
	}
	if branch, attached := strings.CutPrefix(next, symbolic); attached {
		return r.alter(ctx, nil, nil, "symbolic-ref", "-m", movedLog+short(old)+" to "+short(next), "HEAD", branch)
	}
	if m.ID != "" {
		err := r.alter(ctx, nil, nil, "update-ref", "--no-deref", "-m", movedLog+cmp.Or(short(old), m.To)+" to "+m.To, "HEAD", m.ID)
		if err != nil || m.ID == next {
			return err
		}
	}
	return r.alter(ctx, nil, nil, "update-ref", "--no-deref", "-m", reason, "HEAD", next)
}

// updateStash replaces the list of stashes, which must still be the old one.
func (r *repository) updateStash(ctx context.Context, old, next []stashed) error {
	if len(next) == 0 {
		if len(old) == 0 {
			return nil
		}
		now, err := r.readReferences(ctx)
		if err != nil {
			return err
		}
		if !slices.Equal(now.Stash, old) {
			return errMoved
		}
		arguments := []string{"update-ref", "-d", stashRef}
		if !now.torn {
			arguments = append(arguments, old[0].ID)
		}
		return r.alter(ctx, nil, nil, arguments...)
	}
	if r.reftable {
		return r.updateStashTable(ctx, old, next)
	}
	ref, log := filepath.Join(r.common, "refs", "stash"), filepath.Join(r.common, "logs", "refs", "stash")
	release, err := r.lock(ctx, ref)
	if err != nil {
		return err
	}
	defer release()
	now, err := r.readReferences(ctx)
	if err != nil {
		return err
	}
	if !slices.Equal(now.Stash, old) {
		return errMoved
	}
	text, before := &strings.Builder{}, strings.Repeat("0", 2*idSize(r.format))
	for _, entry := range slices.Backward(next) {
		fmt.Fprintf(text, "%s %s %s\t%s\n", before, entry.ID, entry.Who, entry.Message)
		before = entry.ID
	}
	return firstError(r.replace(log, []byte(text.String())), r.replace(ref, []byte(before+"\n")))
}

func (r *repository) updateStashTable(ctx context.Context, old, next []stashed) error {
	for i, entry := range slices.Backward(old) {
		if slices.Contains(next, entry) {
			continue
		}
		if err := r.alter(ctx, nil, nil, "reflog", "delete", "--updateref", "--rewrite", fmt.Sprintf("stash@{%d}", i)); err != nil {
			return err
		}
	}
	for _, entry := range slices.Backward(next) {
		if slices.Contains(old, entry) {
			continue
		}
		name, rest, _ := strings.Cut(entry.Who, " <")
		address, at, _ := strings.Cut(rest, "> ")
		who := []string{"GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + address, "GIT_COMMITTER_DATE=@" + at}
		if err := r.alter(ctx, who, nil, "stash", "store", "--message", entry.Message, entry.ID); err != nil {
			return err
		}
	}
	return nil
}

// tabled are operation files that a repository with tables keeps there.
var tabled = []string{"CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD", "ORIG_HEAD", "AUTO_MERGE", "BISECT_HEAD", "BISECT_EXPECTED_REV", "MERGE_AUTOSTASH"}

func (r *repository) updateOperation(ctx context.Context, old, next map[string][]byte) error {
	for name := range next {
		directory, _, nested := strings.Cut(name, "/")
		if !filepath.IsLocal(filepath.FromSlash(name)) || nested && !slices.Contains(operationDirectories, directory) || !nested && !slices.Contains(operationFiles, name) {
			return fmt.Errorf("the name %q is invalid", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(old)) {
		if _, stays := next[name]; stays {
			continue
		}
		if r.reftable && slices.Contains(tabled, name) {
			if err := r.alter(ctx, nil, nil, "update-ref", "--no-deref", "-d", name); err != nil {
				return err
			}
			continue
		}
		if err := platformfs.Remove(filepath.Join(r.directory, filepath.FromSlash(name))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(next)) {
		if before, known := old[name]; known && bytes.Equal(before, next[name]) {
			continue
		}
		if r.reftable && slices.Contains(tabled, name) {
			// Git removes objects that only an operation names, and a table cannot
			// name one that is gone.
			id := strings.TrimSpace(string(next[name]))
			present, err := r.present(ctx, map[string]bool{id: true})
			if err == nil && present[id] {
				err = r.alter(ctx, nil, nil, "update-ref", "--no-deref", name, id)
			}
			if err != nil {
				return err
			}
			continue
		}
		// An empty file also has a meaning.
		if err := r.replace(filepath.Join(r.directory, filepath.FromSlash(name)), append([]byte{}, next[name]...)); err != nil {
			return err
		}
	}
	for _, directory := range operationDirectories {
		inside := func(name string) bool { return strings.HasPrefix(name, directory+"/") }
		if slices.ContainsFunc(slices.Collect(maps.Keys(old)), inside) && !slices.ContainsFunc(slices.Collect(maps.Keys(next)), inside) {
			if err := os.RemoveAll(filepath.Join(r.directory, directory)); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeIndex replaces the index, whose lock the caller holds.
func (r *repository) writeIndex(x *index) error {
	file, err := newFile(r.temporary())
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if info, err := os.Stat(r.index); err == nil {
		_ = file.Chmod(info.Mode().Perm())
	}
	_, err = file.Write(x.encode(r.format))
	if err = firstError(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return platformfs.Rename(file.Name(), r.index)
}
