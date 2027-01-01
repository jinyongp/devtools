package gitsync

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// repository is one Git repository on either side.
type repository struct {
	*git
	// folder is the working tree.
	folder string
	// directory holds what belongs to one working tree, such as HEAD and the
	// index, and common the objects, branches and settings.
	directory, common string
	// index is the file that lists the staged files.
	index    string
	settings []setting
	format   string
	// reftable repositories keep their references in tables instead of files.
	reftable bool
	// copied repositories belong to devtools, which names them to Git by their
	// directory. Git finds the others itself and checks who owns them.
	copied bool
	// owner is a lock file that is held while this process changes something.
	owner string
	// waiting is called with a lock that another Git command holds.
	waiting func(lock string)
	// abandoned reports that no command can hold a lock any more.
	abandoned func() bool
}

// setting is an entry of the Git configuration. Its name is lowercase except for
// the part between the first and the last dot.
type setting struct{ Name, Value string }

// directoryOf finds the Git directory for a .git entry. It reports false when
// Git would not take the entry for a repository either.
func directoryOf(folder string) (string, bool) {
	entry := filepath.Join(folder, ".git")
	info, err := os.Stat(entry)
	if err != nil {
		return "", false
	}
	if !info.IsDir() {
		data, err := os.ReadFile(entry)
		target, found := strings.CutPrefix(string(data), "gitdir: ")
		if err != nil || !found {
			return "", false
		}
		entry = filepath.FromSlash(strings.TrimRight(target, "\r\n"))
		if !filepath.IsAbs(entry) {
			entry = filepath.Join(folder, entry)
		}
	}
	if _, err := os.Lstat(filepath.Join(entry, "HEAD")); err != nil {
		return "", false
	}
	if _, err := os.Stat(filepath.Join(commonOf(entry), "objects")); err != nil {
		return "", false
	}
	return filepath.Clean(entry), true
}

// commonOf finds the directory that the working trees of a repository share.
func commonOf(directory string) string {
	data, err := os.ReadFile(filepath.Join(directory, "commondir"))
	if err != nil {
		return directory
	}
	common := filepath.FromSlash(strings.TrimRight(string(data), "\r\n"))
	if !filepath.IsAbs(common) {
		common = filepath.Join(directory, common)
	}
	return common
}

// Top returns the top of the repository that holds a folder.
func Top(folder string) (string, bool) {
	for {
		if _, found := directoryOf(folder); found {
			return folder, true
		}
		parent := filepath.Dir(folder)
		if parent == folder {
			return "", false
		}
		folder = parent
	}
}

// Ignores reports whether a repository leaves a folder in it out, as one that
// only keeps the settings in a home directory does with the projects there.
func Ignores(ctx context.Context, top, folder string) bool {
	g, err := findGit(ctx, nil)
	directory, found := directoryOf(top)
	if err != nil || !found {
		return false
	}
	r := newRepository(g, top, directory)
	if _, err := r.run(ctx, nil, "check-ignore", "-q", "--", folder); err != nil {
		return false
	}
	managed, err := r.run(ctx, nil, "ls-files", "-z", "--", folder)
	return err == nil && len(managed) == 0
}

func newRepository(g *git, folder, directory string) *repository {
	return &repository{git: g, folder: folder, directory: directory, common: commonOf(directory), index: filepath.Join(directory, "index"), format: "sha1"}
}

func open(ctx context.Context, g *git, folder, directory string) (*repository, error) {
	r := newRepository(g, folder, directory)
	return r, r.configure(ctx)
}

// configure reads the settings that apply to the repository.
func (r *repository) configure(ctx context.Context) error {
	if r.git == nil {
		return nil
	}
	output, err := r.run(ctx, nil, "config", "--list", "-z")
	if err != nil {
		return err
	}
	r.settings = parseSettings(output)
	if format := strings.ToLower(r.setting("extensions.objectformat")); format != "" {
		r.format = format
	}
	r.reftable = strings.HasPrefix(strings.ToLower(r.setting("extensions.refstorage")), "reftable")
	return nil
}

// parseSettings reads a list that Git separates with zero bytes.
func parseSettings(output []byte) (list []setting) {
	for item := range bytes.SplitSeq(bytes.TrimSuffix(output, []byte{0}), []byte{0}) {
		name, value, assigned := strings.Cut(string(item), "\n")
		if !assigned {
			value = "true"
		}
		if name != "" {
			list = append(list, setting{Name: name, Value: value})
		}
	}
	return list
}

// setting returns the last value, which applies.
func (r *repository) setting(name string) string {
	value := ""
	for _, item := range r.settings {
		if item.Name == name {
			value = item.Value
		}
	}
	return value
}

func (r *repository) enabled(name string) bool {
	switch value := strings.ToLower(r.setting(name)); value {
	case "", "false", "no", "off":
		return false
	case "true", "yes", "on":
		return true
	default:
		number, err := strconv.Atoi(value)
		return err == nil && number != 0
	}
}

func (r *repository) command(ctx context.Context, arguments ...string) *exec.Cmd {
	if !r.copied {
		return r.git.command(ctx, r.folder, arguments...)
	}
	command := r.git.command(ctx, r.directory, arguments...)
	command.Env = append(command.Env, "GIT_DIR="+r.directory)
	return command
}

func (r *repository) run(ctx context.Context, input []byte, arguments ...string) ([]byte, error) {
	return run(ctx, r.command(ctx, arguments...), input)
}

// readFile returns nil for a missing file.
func readFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// staged reads the index.
func (r *repository) staged(ctx context.Context) (*index, error) {
	info, err := os.Stat(r.index)
	if errors.Is(err, fs.ErrNotExist) {
		return &index{}, nil
	}
	if err != nil {
		return nil, err
	}
	result, err := r.readIndex(ctx)
	if err != nil {
		return nil, err
	}
	// Git compares whole seconds. It reads a file as new as the index again,
	// which a later index would hide.
	written := uint32(info.ModTime().Unix())
	for i := range result.entries {
		e := &result.entries[i]
		e.unsure = e.stat.mtime >= written && e.plain()
	}
	return result, nil
}

// readIndex lets Git convert the forms that only it knows, in a copy.
func (r *repository) readIndex(ctx context.Context) (*index, error) {
	data, err := readFile(r.index)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return &index{}, nil
	}
	result, err := parseIndex(data, r.format)
	if !errors.Is(err, errIndexForm) || r.git == nil {
		return result, err
	}
	temporary, err := os.MkdirTemp("", "devtools-index-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temporary)
	name := filepath.Join(temporary, "index")
	if err := os.WriteFile(name, data, 0600); err != nil {
		return nil, err
	}
	command := r.command(ctx, "-c", "core.splitIndex=false", "-c", "index.sparse=false", "update-index", "--no-split-index", "--force-write-index")
	command.Env = append(command.Env, "GIT_INDEX_FILE="+name)
	if _, err := command.Output(); err != nil {
		return nil, gitError(ctx, err, nil)
	}
	if data, err = os.ReadFile(name); err != nil {
		return nil, err
	}
	return parseIndex(data, r.format)
}

// shortest is the number of digits that Git uses for a shortened object name
// here. It depends on the number of packed objects, which the other side does
// not have in the same packs.
func (r *repository) shortest() int {
	count := uint64(0)
	directories := []string{filepath.Join(r.common, "objects")}
	if data, err := os.ReadFile(filepath.Join(directories[0], "info", "alternates")); err == nil {
		for line := range strings.Lines(string(data)) {
			if line = strings.TrimRight(line, "\r\n"); line != "" && line[0] != '#' {
				if line = filepath.FromSlash(line); !filepath.IsAbs(line) {
					line = filepath.Join(directories[0], line)
				}
				directories = append(directories, line)
			}
		}
	}
	for _, directory := range directories {
		packs, _ := filepath.Glob(filepath.Join(directory, "pack", "*.idx"))
		for _, pack := range packs {
			count += packed(pack)
		}
	}
	bits := 0
	for ; count > 0; count >>= 1 {
		bits++
	}
	return max(7, (bits+1)/2)
}

// packed reads the number of objects from the index of a pack.
func packed(path string) uint64 {
	file, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer file.Close()
	// The last of 256 counters follows a header that the first version lacks.
	head := [8]byte{}
	if _, err := io.ReadFull(file, head[:]); err != nil {
		return 0
	}
	at := int64(255 * 4)
	if string(head[:4]) == "\xfftOc" {
		at += 8
	}
	if _, err := file.ReadAt(head[:4], at); err != nil {
		return 0
	}
	return uint64(binary.BigEndian.Uint32(head[:4]))
}

// isID reports whether text is a whole object name.
func (r *repository) isID(text string) bool {
	return len(text) == 2*idSize(r.format) && hexadecimal(text)
}

func hexadecimal(text string) bool {
	_, err := hex.DecodeString(text)
	return err == nil
}
