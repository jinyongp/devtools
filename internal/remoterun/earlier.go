package remoterun

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
)

// Earlier is a command whose result did not arrive here yet.
type Earlier struct {
	ID string `json:"-"`
	// Name is "" for a program that the project does not define.
	Name    string    `json:"name"`
	Program string    `json:"program"`
	Started time.Time `json:"started"`
	Inputs  []string  `json:"inputs"`
	// Declared are the inputs of all commands of the project.
	Declared []string `json:"declared"`
	Outputs  []string `json:"outputs"`
	// Note is the one of the command.
	Note json.RawMessage `json:"note,omitempty"`
}

// A command has a directory here as long as its result may still be on the host.
// The process that waits for it holds the lock there.
const (
	describedName = "command.json"
	// seenName has the offset of the output that was shown, for the next process.
	seenName = "seen"
	// receivedName marks a command whose result is here. The host does not
	// necessarily know that yet.
	receivedName = "received"
	draftPrefix  = "new-"
)

func (p Project) waiting() string { return filepath.Join(p.Private, "runs") }

// slot is the directory of a command that this process waits for.
type slot struct {
	directory string
	release   func()
}

// remember notes a command before it starts.
func (p Project) remember(ctx context.Context, id string, c Command) (*slot, error) {
	draft := filepath.Join(p.waiting(), draftPrefix+id)
	release, err := maintenance.LockExclusive(ctx, filepath.Join(draft, "lock"))
	if err != nil {
		return nil, err
	}
	s := &slot{directory: draft, release: sync.OnceFunc(release)}
	e := Earlier{Name: c.Name, Started: time.Now(), Inputs: c.Inputs, Declared: c.Declared, Outputs: c.Outputs, Note: c.Note}
	if len(c.Arguments) > 0 {
		e.Program = filepath.Base(c.Arguments[0])
	}
	body, err := json.Marshal(e)
	if err == nil {
		err = os.WriteFile(filepath.Join(draft, describedName), body, 0600)
	}
	if err == nil {
		if runtime.GOOS == "windows" {
			// Nothing moves there while something in it is open.
			s.release()
		}
		s.directory = filepath.Join(p.waiting(), id)
		err = os.Rename(draft, s.directory)
	}
	if err != nil {
		s.directory = draft
		s.forget()
		return nil, err
	}
	if runtime.GOOS == "windows" {
		return p.take(ctx, id)
	}
	return s, nil
}

// forget drops a command that has no result for anybody.
func (s *slot) forget() {
	_ = os.RemoveAll(s.directory)
	s.release()
	// Windows keeps the files of a lock until then.
	_ = os.RemoveAll(s.directory)
}

// arrived notes that everything of the command is here.
func (s *slot) arrived() error {
	return os.WriteFile(filepath.Join(s.directory, receivedName), nil, 0600)
}

// leave notes how much output was shown, so that another process can go on.
func (s *slot) leave(seen int64) {
	_ = os.WriteFile(filepath.Join(s.directory, seenName), strconv.AppendInt(nil, seen, 10), 0600)
}

func (s *slot) seen() int64 {
	text, _ := os.ReadFile(filepath.Join(s.directory, seenName))
	offset, _ := strconv.ParseInt(string(text), 10, 64)
	return max(0, offset)
}

// ErrAttended reports that another process waits for the result of a command.
var ErrAttended = errors.New("another devtools process waits for the result of the command")

// take starts to wait for an earlier command.
func (p Project) take(ctx context.Context, id string) (*slot, error) {
	directory := filepath.Join(p.waiting(), id)
	if _, err := os.Lstat(filepath.Join(directory, describedName)); !runID.MatchString(id) || err != nil {
		return nil, ErrNoCommand
	}
	release, free, err := maintenance.TryLockExclusive(ctx, filepath.Join(directory, "lock"))
	if err != nil {
		return nil, err
	}
	if !free {
		return nil, ErrAttended
	}
	return &slot{directory: directory, release: sync.OnceFunc(release)}, nil
}

// ErrNoCommand reports that nothing is known about a command.
var ErrNoCommand = errors.New("no such command waits for its result")

// Earlier lists the commands whose results did not arrive here, the oldest
// first. Attended reports commands that another process waits for.
func (p Project) Earlier(ctx context.Context) (left, attended []Earlier) {
	entries, _ := os.ReadDir(p.waiting())
	for _, entry := range entries {
		id, directory := entry.Name(), filepath.Join(p.waiting(), entry.Name())
		if strings.HasPrefix(id, draftPrefix) {
			if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
				_ = os.RemoveAll(directory)
			}
			continue
		}
		e := Earlier{}
		body, err := os.ReadFile(filepath.Join(directory, describedName))
		if !runID.MatchString(id) || err != nil || json.Unmarshal(body, &e) != nil {
			continue
		}
		if _, err := os.Lstat(filepath.Join(directory, receivedName)); err == nil {
			continue
		}
		e.ID = id
		if s, err := p.take(ctx, id); err == nil {
			s.release()
			left = append(left, e)
		} else if errors.Is(err, ErrAttended) {
			attended = append(attended, e)
		}
	}
	oldest := func(a, b Earlier) int { return a.Started.Compare(b.Started) }
	slices.SortFunc(left, oldest)
	slices.SortFunc(attended, oldest)
	return left, attended
}

// received lists commands that the host can forget.
func (p Project) received() []string {
	entries, _ := os.ReadDir(p.waiting())
	list := []string{}
	for _, entry := range entries {
		if _, err := os.Lstat(filepath.Join(p.waiting(), entry.Name(), receivedName)); err == nil && runID.MatchString(entry.Name()) {
			list = append(list, entry.Name())
		}
	}
	return list
}

// told drops what is known about commands that the host forgot.
func (p Project) told(list []string) {
	for _, id := range list {
		_ = os.RemoveAll(filepath.Join(p.waiting(), id))
	}
}
