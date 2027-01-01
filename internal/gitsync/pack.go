package gitsync

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/wire"
)

// part is a piece of a pack. The last one has no data.
type part struct {
	Data    []byte
	Failure string
}

// present returns those of the objects that exist here.
func (r *repository) present(ctx context.Context, ids map[string]bool) (map[string]bool, error) {
	found := map[string]bool{}
	if len(ids) == 0 {
		return found, nil
	}
	output, err := r.run(ctx, []byte(strings.Join(slices.Sorted(maps.Keys(ids)), "\n")+"\n"), "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(output)) {
		if id := strings.TrimSpace(line); ids[id] {
			found[id] = true
		}
	}
	return found, nil
}

// selection lists the objects of one pack.
type selection struct {
	// want are the objects to send with everything that they refer to, and have
	// those that the other side already has in the same way.
	want, have map[string]bool
	// staged adds all staged files.
	staged bool
}

// wanted names the objects that lead from one state to another.
func wanted(base, target state) selection {
	s := selection{want: target.objects(), have: base.roots()}
	maps.DeleteFunc(s.want, func(id string, _ bool) bool { return s.have[id] })
	return s
}

// complete reports whether everything behind the objects is here, as Git checks
// after it fetched them.
func (r *repository) complete(ctx context.Context, ids map[string]bool, partial bool) bool {
	if len(ids) == 0 {
		return true
	}
	arguments := []string{"rev-list", "--objects", "--stdin", "--quiet", "--not", "--all"}
	if partial {
		arguments = append(arguments, "--exclude-promisor-objects")
	}
	_, err := r.run(ctx, selection{want: ids}.list(), arguments...)
	return err == nil || ctx.Err() != nil
}

// addStaged adds all staged files, and what Git keeps of resolved conflicts.
func (s *selection) addStaged(staged *index, format string) {
	s.staged = len(staged.entries) > 0
	s.addUndone(staged.undo, format)
}

// addChange adds the files of a change.
func (s *selection) addChange(change *indexChange, format string) {
	for at := range change.Entries {
		if e := &change.Entries[at]; e.Mode != modeGitlink {
			s.want[textID(e.ID)] = true
		}
	}
	s.addUndone(change.Undo, format)
}

func (s *selection) addUndone(data []byte, format string) {
	ids, _ := undone(data, format)
	for _, id := range ids {
		s.want[id] = true
	}
}

func (s selection) empty() bool { return len(s.want) == 0 && !s.staged }

// list names the objects for Git.
func (s selection) list() []byte {
	input := &bytes.Buffer{}
	for _, id := range slices.Sorted(maps.Keys(s.want)) {
		input.WriteString(id + "\n")
	}
	for _, id := range slices.Sorted(maps.Keys(s.have)) {
		input.WriteString("^" + id + "\n")
	}
	return input.Bytes()
}

// sendPack sends the objects as Git packs them. Objects that are missing in a
// partial repository stay out.
func (r *repository) sendPack(ctx context.Context, s *wire.Stream, selected selection, partial bool) error {
	arguments := []string{"pack-objects", "--revs", "--stdout", "--thin", "--delta-base-offset", "-q"}
	if selected.staged {
		arguments = append(arguments, "--indexed-objects")
	}
	if partial {
		arguments = append(arguments, "--missing=allow-any")
	}
	command := r.command(ctx, arguments...)
	command.Env = append(command.Env, "GIT_INDEX_FILE="+r.index)
	problem := &bytes.Buffer{}
	command.Stdin, command.Stderr = bytes.NewReader(selected.list()), problem
	output, err := command.StdoutPipe()
	if err == nil {
		err = command.Start()
	}
	if err != nil {
		return err
	}
	sendErr := sendData(s, output)
	if sendErr != nil {
		_ = command.Cancel()
	}
	err = gitError(ctx, command.Wait(), problem.Bytes())
	if sendErr != nil {
		return sendErr
	}
	last := part{}
	if err != nil {
		last.Failure = err.Error()
	}
	return errors.Join(err, s.Send(last))
}

// sendData sends everything but the last part. Only an error of the connection
// counts.
func sendData(s *wire.Stream, source io.Reader) error {
	buffer := make([]byte, 64<<10)
	for {
		n, err := io.ReadFull(source, buffer)
		if n > 0 {
			if err := s.Send(part{Data: buffer[:n]}); err != nil {
				return err
			}
		}
		if err != nil {
			return nil
		}
	}
}

// packReader reads the parts of a pack as one stream.
type packReader struct {
	stream *wire.Stream
	rest   []byte
	// ended is set after the last part, and failed when the connection broke.
	ended  bool
	failed error
}

func (p *packReader) Read(b []byte) (int, error) {
	for len(p.rest) == 0 {
		if p.failed != nil {
			return 0, p.failed
		}
		if p.ended {
			return 0, io.EOF
		}
		next := part{}
		if p.failed = p.stream.Receive(&next); p.failed != nil {
			return 0, p.failed
		}
		if p.ended = len(next.Data) == 0; p.ended && next.Failure != "" {
			p.failed = errors.New(next.Failure)
		}
		p.rest = next.Data
	}
	n := copy(b, p.rest)
	p.rest = p.rest[n:]
	return n, nil
}

// looseLimit is the number of objects up to which Git stores them one by one,
// as it does when it fetches.
const looseLimit = 100

// receivePack adds the objects of a pack. All of it is read in any case.
func (r *repository) receivePack(ctx context.Context, s *wire.Stream, partial bool) error {
	source := &packReader{stream: s}
	reader := bufio.NewReaderSize(source, 64<<10)
	add := func() error {
		head, err := reader.Peek(12)
		if err != nil {
			return err
		}
		if string(head[:4]) != "PACK" {
			return errors.New("the received objects are damaged")
		}
		count := binary.BigEndian.Uint32(head[8:])
		arguments := []string{"index-pack", "--stdin", "--fix-thin"}
		switch {
		case count == 0:
			return nil
		case partial:
			arguments = append(arguments, "--promisor")
		case count < looseLimit:
			arguments = []string{"unpack-objects", "-q"}
		}
		command, problem := r.command(ctx, arguments...), &bytes.Buffer{}
		command.Stdin, command.Stderr = reader, problem
		return gitError(ctx, command.Run(), problem.Bytes())
	}
	err := add()
	if _, drained := io.Copy(io.Discard, source); drained != nil {
		return drained
	}
	return err
}

// textID turns the name of a staged object into text.
func textID(id string) string { return hex.EncodeToString([]byte(id)) }
