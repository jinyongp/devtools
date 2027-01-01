package gitsync

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/jinyongp/devtools/internal/foldersync"
)

// plain reports an entry whose file Git compares with the staged content.
func (e *indexEntry) plain() bool {
	return e.Stage == 0 && e.Mode != modeGitlink && e.Flags&(flagSkipWorktree|flagIntentToAdd|flagAssumeValid) == 0
}

const modeLink = 0120000

// matches reports whether Git last saw the file with this stamp. Git can store
// whole seconds only.
func (s fileStat) matches(stamp foldersync.Stamp) bool {
	same := func(seconds, nanos uint32, at int64) bool {
		return seconds == uint32(at/1e9) && (nanos == uint32(at%1e9) || nanos == 0)
	}
	return s.size == uint32(stamp.Size) && same(s.mtime, s.mtimeNanos, stamp.Time) &&
		(stamp.Change == 0 || same(s.ctime, s.ctimeNanos, stamp.Change)) && (stamp.Node == 0 || s.node == uint32(stamp.Node))
}

func joined(root, path string) string {
	if root == "" {
		return path
	}
	return root + "/" + path
}

// dirty lists the tracked files whose content is not the staged one. Git
// decides about those that changed since it last looked, with its filters. The
// index here then learns about unchanged files that the exchange wrote.
func (r *repository) dirty(ctx context.Context, root string, staged *index, files foldersync.Files) ([]string, error) {
	unknown, stale := []string{}, false
	fresh := map[string]bool{}
	for i := range staged.entries {
		e := &staged.entries[i]
		if !e.plain() {
			continue
		}
		stamp, settled := foldersync.Stamp{}, true
		if e.Mode == modeLink {
			if info, err := os.Lstat(r.path(e.Path)); err == nil {
				stamp = foldersync.StampOf(info)
			}
		} else {
			stamp, settled, _ = files.Stamp(joined(root, e.Path))
		}
		if !settled || e.unsure || !e.stat.matches(stamp) {
			unknown = append(unknown, e.Path)
			fresh[e.Path] = e.stat == (fileStat{}) || files.Written(joined(root, e.Path))
		}
	}
	if len(unknown) == 0 {
		return nil, nil
	}
	command := r.command(ctx, "status", "--porcelain=v1", "-z", "--untracked-files=no", "--ignore-submodules=all", "--no-renames")
	command.Env = append(command.Env, "GIT_INDEX_FILE="+r.index)
	output, err := run(ctx, command, nil)
	if err != nil {
		return nil, err
	}
	modified := map[string]bool{}
	for item := range strings.SplitSeq(string(output), "\x00") {
		// Two letters for the index and the file, a space and the path.
		if len(item) > 3 && item[1] != ' ' {
			modified[item[3:]] = true
		}
	}
	list := []string{}
	for _, path := range unknown {
		if !modified[path] {
			info, err := os.Lstat(r.path(path))
			// The sent content must be the one that Git compared.
			stamp, _, found := files.Stamp(joined(root, path))
			if err == nil && (info.Mode()&os.ModeSymlink != 0 || found && stamp == foldersync.StampOf(info)) {
				stale = stale || fresh[path]
				continue
			}
		}
		list = append(list, path)
	}
	if stale {
		// It fails when a file has unstaged changes, and when another command is
		// changing the index, which then looks at the files itself.
		command := r.command(ctx, "update-index", "-q", "--refresh")
		command.Env = append(command.Env, "GIT_INDEX_FILE="+r.index)
		_ = command.Run()
	}
	return list, ctx.Err()
}

func (r *repository) path(path string) string {
	return filepath.Join(r.folder, filepath.FromSlash(path))
}

// settle makes the index know the files that the exchange put in place, so that
// Git finds them unchanged without reading them. This also holds for files that
// it could not compare because a filter is missing.
func (r *repository) settle(root string, staged *index, dirty []string, files foldersync.Files) {
	changed := map[string]bool{}
	for _, path := range dirty {
		changed[path] = true
	}
	for i := range staged.entries {
		e := &staged.entries[i]
		if !e.plain() {
			continue
		}
		unsure := e.unsure
		e.unsure = false
		var stamp foldersync.Stamp
		link := e.Mode == modeLink
		if !link {
			var found bool
			if stamp, _, found = files.Stamp(joined(root, e.Path)); !found {
				e.stat = fileStat{}
				continue
			}
		}
		if changed[e.Path] {
			// Git has to look at it.
			e.stat = fileStat{}
			continue
		}
		if !link && !unsure && e.stat.matches(stamp) {
			continue
		}
		info, err := os.Lstat(r.path(e.Path))
		if err != nil || link != (info.Mode()&os.ModeSymlink != 0) || !link && foldersync.StampOf(info) != stamp {
			e.stat = fileStat{}
			continue
		}
		e.stat = statOf(info)
	}
}
