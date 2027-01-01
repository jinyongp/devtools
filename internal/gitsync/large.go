package gitsync

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/wire"
)

// Git LFS keeps the content of large files in a directory of its own. Git's
// objects only hold pointers that name the content by its SHA-256 digest.

// large is the content behind a pointer.
type large struct {
	Name string
	// Path is a file of the folder with the same content, "" when the content is
	// sent.
	Path string
}

const (
	pointerLimit = 1024
	// largeDirectory is where the copies keep the content.
	largeDirectory = "lfs"
)

var (
	pointerLine = regexp.MustCompile(`(?m)^oid sha256:([0-9a-f]{64})$`)
	largeName   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func (r *repository) largeDirectory() string {
	directory := filepath.FromSlash(r.setting("lfs.storage"))
	if directory == "" {
		directory = largeDirectory
	}
	if !filepath.IsAbs(directory) {
		directory = filepath.Join(r.common, directory)
	}
	return filepath.Join(directory, "objects")
}

func (r *repository) largeFile(name string) string {
	return filepath.Join(r.largeDirectory(), name[:2], name[2:4], name)
}

// hasLarge reports whether Git LFS keeps something here.
func (r *repository) hasLarge() bool {
	_, err := os.Stat(r.largeDirectory())
	return err == nil
}

// pointers finds the large files that are behind the selected objects and kept
// here. leave reports paths to leave out.
func (r *repository) pointers(ctx context.Context, selected selection, leave func(path string) bool) ([]string, error) {
	if selected.empty() || !r.hasLarge() {
		return nil, nil
	}
	arguments := []string{"rev-list", "--objects", "--stdin", "--missing=allow-any", "--filter=blob:limit=" + strconv.Itoa(pointerLimit)}
	if selected.staged {
		arguments = append(arguments, "--indexed-objects")
	}
	command := r.command(ctx, arguments...)
	command.Env = append(command.Env, "GIT_INDEX_FILE="+r.index)
	objects, err := run(ctx, command, selected.list())
	if err != nil {
		return nil, err
	}
	kinds, err := r.run(ctx, objects, "cat-file", "--batch-check=%(objecttype) %(objectsize) %(objectname) %(rest)")
	if err != nil {
		return nil, err
	}
	small := &bytes.Buffer{}
	for line := range strings.Lines(string(kinds)) {
		fields := strings.SplitN(strings.TrimSuffix(line, "\n"), " ", 4)
		if len(fields) < 4 || fields[0] != "blob" || leave != nil && fields[3] != "" && leave(fields[3]) {
			continue
		}
		if size, err := strconv.Atoi(fields[1]); err == nil && size < pointerLimit {
			small.WriteString(fields[2] + "\n")
		}
	}
	contents, err := r.run(ctx, small.Bytes(), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	found := map[string]bool{}
	for reader := bufio.NewReader(bytes.NewReader(contents)); ; {
		// A line with the size, the content and a line break.
		head, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		size, err := strconv.Atoi(strings.TrimSpace(head[strings.LastIndexByte(head, ' ')+1:]))
		if err != nil {
			continue
		}
		content := make([]byte, size+1)
		if _, err := io.ReadFull(reader, content); err != nil {
			break
		}
		if match := pointerLine.FindSubmatch(content); match != nil && bytes.HasPrefix(content, []byte("version http")) {
			if name := string(match[1]); !found[name] {
				_, err := os.Stat(r.largeFile(name))
				found[name] = err == nil
			}
		}
	}
	maps.DeleteFunc(found, func(_ string, here bool) bool { return !here })
	return slices.Sorted(maps.Keys(found)), nil
}

// largeThere lists what the other side needs to have the same large files. It
// can take those of the files in the folder from its own copy.
func (i *item) largeThere(files foldersync.Files) []large {
	if !i.hasLarge() {
		return nil
	}
	list, known := []large{}, map[string]bool{}
	previous := &index{}
	if i.base != nil {
		previous = i.baseStaged
	}
	for at := range i.staged.entries {
		e := &i.staged.entries[at]
		if !e.plain() || e.Mode == modeLink {
			continue
		}
		digest, found := files.Digest(joined(i.root, e.Path))
		name := hex.EncodeToString(digest[:])
		if !found || known[name] {
			continue
		}
		if old, same := previous.find(e.Path); same && old.ID == e.ID && !i.large[name] {
			continue
		}
		if _, err := os.Stat(i.largeFile(name)); err == nil {
			known[name], list = true, append(list, large{Name: name, Path: e.Path})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(i.large)) {
		if !known[name] {
			list = append(list, large{Name: name})
		}
	}
	return list
}

// sentLarge names those whose content is sent.
func sentLarge(list []large) []string {
	names := []string{}
	for _, l := range list {
		if l.Path == "" {
			names = append(names, l.Name)
		}
	}
	return names
}

// sendLarge sends the content of large files in order.
func (r *repository) sendLarge(s *wire.Stream, names []string) error {
	for _, name := range names {
		last := part{}
		if file, err := os.Open(r.largeFile(name)); err != nil {
			// The other side goes on without it.
			last.Failure = err.Error()
		} else {
			err = sendData(s, file)
			_ = file.Close()
			if err != nil {
				return err
			}
		}
		if err := s.Send(last); err != nil {
			return err
		}
	}
	return nil
}

// receiveLarge adds large files that are not here yet. All of them are read in
// any case.
func (r *repository) receiveLarge(s *wire.Stream, names []string) error {
	var failure error
	for _, name := range names {
		source := &packReader{stream: s}
		if failure == nil && !largeName.MatchString(name) {
			failure = fmt.Errorf("the name %q is invalid", name)
		}
		if failure == nil {
			failure = r.addLarge(name, func(file *os.File) error {
				digest := sha256.New()
				if _, err := io.Copy(io.MultiWriter(file, digest), source); err != nil {
					return err
				}
				if hex.EncodeToString(digest.Sum(nil)) != name {
					return errOther
				}
				return nil
			})
			if source.ended && source.failed != nil {
				// It disappeared on the other side.
				failure = nil
			}
		}
		if _, err := io.Copy(io.Discard, source); err != nil && !source.ended {
			return err
		}
	}
	return failure
}

// errOther reports that a file does not have the content that its name says.
var errOther = errors.New("the content changed")

func (r *repository) addLarge(name string, fill func(file *os.File) error) error {
	path := r.largeFile(name)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	// Git LFS keeps incomplete files here and removes old ones with such a name.
	temporary := filepath.Join(filepath.Dir(r.largeDirectory()), "tmp", name+"-"+r.tag())
	if err := firstError(os.MkdirAll(filepath.Dir(path), 0777), os.MkdirAll(filepath.Dir(temporary), 0777)); err != nil {
		return err
	}
	file, err := newFile(temporary)
	if err != nil {
		return err
	}
	defer os.Remove(temporary)
	if err := firstError(fill(file), file.Close()); err != nil {
		if errors.Is(err, errOther) {
			return nil
		}
		return err
	}
	if err := platformfs.Rename(temporary, path); err != nil {
		// Git LFS removes incomplete files of content that came in meanwhile.
		if _, missing := os.Stat(path); missing != nil {
			return err
		}
	}
	return nil
}

// copyLarge takes the content from a file that the exchange put in place.
func (c *copied) copyLarge(l large, files foldersync.Files) error {
	if !largeName.MatchString(l.Name) || !filepath.IsLocal(filepath.FromSlash(l.Path)) {
		return fmt.Errorf("the name %q is invalid", l.Name)
	}
	stamp, _, found := files.Stamp(joined(c.ask.Root, l.Path))
	if !found {
		return nil
	}
	return c.addLarge(l.Name, func(file *os.File) error {
		source, err := os.Open(c.path(l.Path))
		if err != nil {
			return errOther
		}
		defer source.Close()
		if _, err := io.Copy(file, source); err != nil {
			return err
		}
		if info, err := os.Lstat(c.path(l.Path)); err != nil || foldersync.StampOf(info) != stamp {
			return errOther
		}
		return nil
	})
}

// storeLarge receives the large files of a repository. Those in the folder only
// serve Git LFS, which needs them to bring a changed file back.
func (c *copied) storeLarge(s *wire.Stream, list []large, files foldersync.Files) error {
	err := c.receiveLarge(s, sentLarge(list))
	if len(programs(c.search, "git-lfs")) == 0 {
		return err
	}
	for _, l := range list {
		if err == nil && l.Path != "" {
			err = c.copyLarge(l, files)
		}
	}
	return err
}
