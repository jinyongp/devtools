package tasks

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/storageupgrade"
)

var errReadChanged = errors.New("task generation or file changed during read")

// A point captures an append-only prefix, not a lease. Handles are closed
// before handing bytes to the decoder, including on Windows where a long
// lived handle could otherwise prevent replacement or generation cleanup.
type readPoint struct {
	compareBasis            bool
	from                    int
	store                   Store
	info                    taskStorageInfo
	wal, snapshot           os.FileInfo
	incomplete              bool
	frames                  int
	verified, checkpointDue bool
}

func readInfo(path string) (os.FileInfo, error) {
	f, err := platformfs.OpenPrivate(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return privateTaskFileInfo(f)
}

func (s Store) capturePoint(ctx context.Context, access maintenance.ProfileAccess) (*readPoint, *protocol.Error) {
	root := maintenance.Root(s.Directory)
	release, err := maintenance.AcquireProfile(ctx, root, s.path()+".lock", access)
	if err != nil {
		return nil, s.queryGateError(ctx, err)
	}
	defer release()
	if e := profilekey.CheckStorageAddress(ctx, root, s.Profile); e != nil {
		return nil, e
	}
	info, e := s.resolveStorage()
	if e != nil {
		return nil, e
	}
	p := &readPoint{store: s, info: info}
	if info.V3 == nil {
		if info.Profile.Mode != profilekey.ModeNone {
			return nil, storageupgrade.Required("tasks")
		}
		return p, nil
	}
	p.wal, err = readInfo(info.V3.WAL)
	if err != nil {
		return nil, storageErrorAt("read_wal", "task_wal", err)
	}
	// A snapshot is dispensable. Validation or access failures fall back
	// to the authoritative WAL from the same point.
	p.snapshot, _ = readInfo(info.V3.Snapshot)
	return p, nil
}

func (p *readPoint) guard(ctx context.Context, fn func() error) error {
	s := p.store
	root := maintenance.Root(s.Directory)
	release, err := maintenance.AcquireProfile(ctx, root, s.path()+".lock", maintenance.ProfileQuery)
	if err != nil {
		return err
	}
	defer release()
	if e := profilekey.CheckStorageAddress(ctx, root, s.Profile); e != nil {
		return e
	}
	now, e := s.resolveStorage()
	if e != nil {
		return e
	}
	if !sameTaskStorageResolution(p.info, now) {
		return errReadChanged
	}
	return fn()
}

type pointReader struct {
	ctx    context.Context
	p      *readPoint
	path   string
	info   os.FileInfo
	offset int64
}

func (r *pointReader) Read(buf []byte) (n int, err error) {
	left := r.info.Size() - r.offset
	if left == 0 {
		return 0, io.EOF
	}
	if left < 0 {
		return 0, errReadChanged
	}
	buf = buf[:min(int64(len(buf)), left, 1<<20)]
	err = r.p.guard(r.ctx, func() error {
		file, e := platformfs.OpenPrivate(r.path, os.O_RDONLY, 0)
		if e != nil {
			return e
		}
		defer file.Close()
		info, e := privateTaskFileInfo(file)
		if e != nil {
			return e
		}
		if !os.SameFile(info, r.info) || info.Size() < r.info.Size() || (info.Size() == r.info.Size() && !info.ModTime().Equal(r.info.ModTime())) {
			return errReadChanged
		}
		n, e = file.ReadAt(buf, r.offset)
		return e
	})
	r.offset += int64(n)
	return n, err
}

func (p *readPoint) reader(ctx context.Context, path string, info os.FileInfo, offset int64) io.Reader {
	size := min(int64(1<<20), max(int64(1), info.Size()-offset))
	return bufio.NewReaderSize(&pointReader{ctx, p, path, info, offset}, int(size))
}

func (p *readPoint) scan(ctx context.Context, offset int64, visit func(walFrame) error) (walScan, error) {
	r := p.reader(ctx, p.info.V3.WAL, p.wal, offset)
	return scanWALStream(r, offset, p.wal.Size(), false, func(frame walFrame) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return visit(frame)
	})
}

func (p *readPoint) apply(ctx context.Context, state *State, frame walFrame) error {
	read := func(v v3Resolution, f walFrame) (receiptCoordination, bool, error) {
		var receipt receiptCoordination
		var ok bool
		err := p.guard(ctx, func() error {
			var err error
			receipt, ok, err = readFrameReceipt(v, f)
			return err
		})
		return receipt, ok, err
	}
	_, _, err := applyReadFrames(ctx, *p.info.V3, state, []walFrame{frame}, state.Revision, read)
	return err
}

func (p *readPoint) load(ctx context.Context, history bool) (*State, error) {
	if p.info.V3 == nil {
		return NewState(), nil
	}
	if !history && p.snapshot != nil {
		var snap materializedState
		if err := decodeStoredDocument(p.reader(ctx, p.info.V3.Snapshot, p.snapshot, 0), &snap); err == nil {
			if state, err := snap.state(p.store.Profile); err == nil && state.Version == JournalVersion {
				start := snap.WALOffset
				if p.from > 0 {
					if p.from < snap.Revision {
						state = NewState()
						start = 0
					}
					state.edits = &editWindow{from: p.from, compareBasis: p.compareBasis}
				}
				scan, err := p.scan(ctx, start, func(frame walFrame) error {
					if frame.EndOffset > snap.WALOffset {
						p.frames++
					}
					return p.apply(ctx, state, frame)
				})
				if err == nil {
					p.incomplete = scan.IncompleteTail
					state.checkpoint = &checkpointBasis{root: p.info.V3.Root, walOffset: snap.WALOffset, lastEventAt: snap.LastEventAt, historyComplete: state.historyComplete}
					return state, nil
				}
				if errors.Is(err, errReadChanged) || ctx.Err() != nil {
					return nil, err
				}
			}
		}
	}
	state := NewState()
	if p.from > 0 {
		state.edits = &editWindow{from: p.from, compareBasis: p.compareBasis}
	}
	_, err := p.scan(ctx, 0, func(frame walFrame) error { return p.apply(ctx, state, frame) })
	return state, err
}

func (s Store) readState(ctx context.Context, history bool, access maintenance.ProfileAccess) (*State, *protocol.Error) {
	return s.readSince(ctx, history, access, 0)
}

func (s Store) readSince(ctx context.Context, history bool, access maintenance.ProfileAccess, from int, action ...string) (*State, *protocol.Error) {
	for attempt := 0; attempt < 2; attempt++ {
		p, e := s.capturePoint(ctx, access)
		if e != nil {
			return nil, e
		}
		endDecode := progress.Measure(ctx, "task.decode")
		p.from = from
		p.compareBasis = len(action) > 0 && compareBasis(action[0])
		state, err := p.load(ctx, history)
		endDecode()
		if ctx.Err() != nil {
			return nil, protocol.ContextError(ctx.Err())
		}
		if errors.Is(err, errReadChanged) {
			continue
		}
		if err != nil {
			var condition *protocol.Error
			if errors.As(err, &condition) {
				return nil, condition
			}
			return nil, storageErrorAt("load_current", "task_wal", err)
		}
		state.observation = p
		return state, nil
	}
	return nil, failure("revision_conflict", "Task storage was replaced while reading. Retry the query.")
}
