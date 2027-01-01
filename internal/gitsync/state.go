package gitsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// state is what Git knows about a repository besides its objects and settings.
type state struct {
	// Head is "ref: " and a branch, or the object name of a commit.
	Head string
	// Moved tells how HEAD came to a commit without a branch.
	Moved moved
	// Refs are branches, tags and other references with an object name or, like
	// Head, another reference.
	Refs map[string]string
	// Stash lists the newest entry first.
	Stash []stashed
	// Operation holds the files of an unfinished merge, rebase, cherry-pick,
	// revert or bisect.
	Operation map[string][]byte
	// Index identifies the staged files.
	Index string
	// torn reports that an interrupted exchange wrote the list of stashes but not
	// the reference to the newest one.
	torn bool
}

type stashed struct{ ID, Who, Message string }

// moved is the last switch to another commit. Git shows its target.
type moved struct{ To, ID string }

const (
	symbolic = "ref: "
	movedLog = "checkout: moving from "
)

// Files that Git keeps while an operation is unfinished, or to undo one.
var (
	operationFiles = []string{
		"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE", "MERGE_AUTOSTASH", "SQUASH_MSG", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD",
		"ORIG_HEAD", "AUTO_MERGE", "BISECT_HEAD", "BISECT_LOG", "BISECT_NAMES", "BISECT_START", "BISECT_TERMS", "BISECT_RUN",
		"BISECT_ANCESTORS_OK", "BISECT_FIRST_PARENT", "BISECT_EXPECTED_REV",
	}
	operationDirectories = []string{"rebase-merge", "rebase-apply", "sequencer"}
)

const (
	stashRef = "refs/stash"
	// ownRefs hold what an exchange could not put in its place.
	ownRefs = "refs/devtools/"
)

func kept(ref string) bool {
	return !strings.HasPrefix(ref, ownRefs) && !strings.HasPrefix(ref, "refs/prefetch/")
}

// read returns the current state and the staged files.
func (r *repository) read(ctx context.Context) (state, *index, error) {
	s, err := r.readReferences(ctx)
	if err != nil {
		return s, nil, err
	}
	if err := r.readOperation(&s); err != nil {
		return s, nil, err
	}
	staged, err := r.staged(ctx)
	if err != nil {
		return s, nil, err
	}
	s.Index = staged.identity()
	return s, staged, nil
}

// readReferences leaves out the staged files and most files of an operation.
func (r *repository) readReferences(ctx context.Context) (s state, err error) {
	s.Refs, s.Operation = map[string]string{}, map[string][]byte{}
	arguments := []string{"for-each-ref", "--format=%(objectname)%00%(symref)%00%(refname)"}
	if r.reftable {
		arguments = append(arguments, "--include-root-refs")
	}
	output, err := r.run(ctx, nil, arguments...)
	if err != nil {
		return s, err
	}
	newest := ""
	for line := range bytes.Lines(output) {
		fields := strings.SplitN(strings.TrimSuffix(string(line), "\n"), "\x00", 3)
		if len(fields) != 3 {
			continue
		}
		value, name := fields[0], fields[2]
		if fields[1] != "" {
			value = symbolic + fields[1]
		}
		switch {
		case name == "HEAD":
			s.Head = value
		case !strings.HasPrefix(name, "refs/"):
			if slices.Contains(operationFiles, name) {
				s.Operation[name] = []byte(value + "\n")
			}
		case name == stashRef:
			newest = value
		case kept(name):
			s.Refs[name] = value
		}
	}
	if r.reftable {
		if s.Head == "" {
			// A branch without a commit is not listed.
			if output, err = r.run(ctx, nil, "symbolic-ref", "HEAD"); err != nil {
				return s, err
			}
			s.Head = symbolic + strings.TrimSpace(string(output))
		}
		if s.Moved, err = r.readMovedTable(ctx, s.Head); err != nil {
			return s, err
		}
		return s, r.readStashLog(ctx, &s)
	}
	head, err := os.ReadFile(filepath.Join(r.directory, "HEAD"))
	if err != nil {
		return s, err
	}
	s.Head = strings.TrimSpace(string(head))
	if branch, found := strings.CutPrefix(s.Head, "ref:"); found {
		s.Head = symbolic + strings.TrimSpace(branch)
	}
	if !strings.HasPrefix(s.Head, symbolic) {
		log, err := r.readLog(filepath.Join(r.directory, "logs", "HEAD"))
		if err != nil {
			return s, err
		}
		for _, entry := range log {
			if s.Moved = movedBy(entry.ID, entry.Message); s.Moved.ID != "" {
				break
			}
		}
	}
	s.Stash, err = r.readLog(filepath.Join(r.common, "logs", "refs", "stash"))
	s.torn = len(s.Stash) > 0 && s.Stash[0].ID != newest
	return s, err
}

// readLog returns the entries of a reference, the newest first.
func (r *repository) readLog(path string) ([]stashed, error) {
	log, err := readFile(path)
	if err != nil {
		return nil, err
	}
	var list []stashed
	for line := range strings.Lines(string(log)) {
		// The object names before and after, who did it, and after a tab why.
		entry, message, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		_, entry, _ = strings.Cut(entry, " ")
		id, who, _ := strings.Cut(entry, " ")
		if r.isID(id) {
			list = append(list, stashed{ID: id, Who: who, Message: message})
		}
	}
	slices.Reverse(list)
	return list, nil
}

// movedBy understands the message that Git leaves for a switch.
func movedBy(id, message string) moved {
	rest, found := strings.CutPrefix(message, movedLog)
	at := strings.LastIndex(rest, " to ")
	if !found || at < 0 {
		return moved{}
	}
	return moved{To: rest[at+4:], ID: id}
}

func (r *repository) readMovedTable(ctx context.Context, head string) (moved, error) {
	if strings.HasPrefix(head, symbolic) {
		return moved{}, nil
	}
	output, err := r.run(ctx, nil, "reflog", "show", "--format=%H%x00%gs", "HEAD")
	if err != nil {
		return moved{}, err
	}
	for line := range strings.Lines(string(output)) {
		id, message, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\x00")
		if m := movedBy(id, message); m.ID != "" {
			return m, nil
		}
	}
	return moved{}, nil
}

// readStashLog asks Git for the entries, for which it has no plain file.
func (r *repository) readStashLog(ctx context.Context, s *state) error {
	if _, err := r.run(ctx, nil, "rev-parse", "--quiet", "--verify", stashRef); err != nil {
		if ctx.Err() != nil {
			return err
		}
		return nil
	}
	output, err := r.run(ctx, nil, "reflog", "show", "--date=raw", "--format=%H%x00%gn <%ge>%x00%gd%x00%gs", stashRef)
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(output)) {
		fields := strings.SplitN(strings.TrimSuffix(line, "\n"), "\x00", 4)
		if len(fields) != 4 {
			continue
		}
		_, at, _ := strings.Cut(strings.TrimSuffix(fields[2], "}"), "@{")
		s.Stash = append(s.Stash, stashed{ID: fields[0], Who: fields[1] + " " + at, Message: fields[3]})
	}
	return nil
}

func (r *repository) readOperation(s *state) error {
	for _, name := range operationFiles {
		if _, known := s.Operation[name]; known {
			continue
		}
		data, err := readFile(filepath.Join(r.directory, name))
		if err != nil {
			return err
		}
		if data != nil {
			s.Operation[name] = data
		}
	}
	for _, name := range operationDirectories {
		root := filepath.Join(r.directory, name)
		err := filepath.WalkDir(root, func(path string, item fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil || !item.Type().IsRegular() {
				return err
			}
			data, err := readFile(path)
			if err != nil || data == nil {
				return err
			}
			relative, err := filepath.Rel(r.directory, path)
			s.Operation[filepath.ToSlash(relative)] = data
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// name identifies a state by its content.
func (s state) name() string {
	digest := sha256.New()
	add := func(parts ...string) {
		for _, part := range parts {
			_, _ = digest.Write(binary.AppendUvarint(nil, uint64(len(part))))
			_, _ = digest.Write([]byte(part))
		}
	}
	add(s.Head, s.Moved.To, s.Moved.ID, s.Index)
	for _, name := range slices.Sorted(maps.Keys(s.Refs)) {
		add(name, s.Refs[name])
	}
	add("stash")
	for _, entry := range s.Stash {
		add(entry.ID, entry.Who, entry.Message)
	}
	add("operation")
	for _, name := range slices.Sorted(maps.Keys(s.Operation)) {
		add(name, string(s.Operation[name]))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

var objectNames = regexp.MustCompile(`\b[0-9a-f]{40}(?:[0-9a-f]{24})?\b`)

// roots returns the names of objects that Git keeps with everything behind them
// as long as it has the state.
func (s state) roots() map[string]bool {
	found := map[string]bool{}
	for _, value := range append(slices.Collect(maps.Values(s.Refs)), s.Head) {
		if !strings.HasPrefix(value, symbolic) && value != "" {
			found[value] = true
		}
	}
	for _, entry := range s.Stash {
		found[entry.ID] = true
	}
	return found
}

// objects returns all object names in a state except those of staged files.
func (s state) objects() map[string]bool {
	found := s.roots()
	if s.Moved.ID != "" {
		found[s.Moved.ID] = true
	}
	for _, data := range s.Operation {
		for _, id := range objectNames.FindAll(data, -1) {
			found[string(id)] = true
		}
	}
	return found
}

func sameOperation(a, b map[string][]byte) bool { return maps.EqualFunc(a, b, bytes.Equal) }
