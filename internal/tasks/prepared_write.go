package tasks

import (
	"context"
	"os"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
)

// A speculative transition is usable only for the exact observed WAL and
// execution owner. Receipt replay and recovery always take precedence.
type preparedWrite struct {
	base       *State
	run        string
	events     []Event
	result     Object
	credential string
	ready      bool
	condition  *protocol.Error
}

func (s Store) prepareWrite(ctx context.Context, r Request) *preparedWrite {
	defer progress.Measure(ctx, "task.prepare")()
	c, _ := protocol.ParseEditCondition("", r.Options["if-match"])
	state, e := s.readSince(ctx, false, maintenance.ProfileQuery, c.Position, r.Action)
	if e != nil || state.Version != JournalVersion || !state.historyComplete || state.checkpoint == nil {
		return nil
	}
	return prepareOn(ctx, r, state)
}

func prepareOn(ctx context.Context, r Request, state *State) *preparedWrite {
	p := state.observation
	if p == nil || p.info.V3 == nil || p.incomplete {
		return nil
	}
	v := *p.info.V3
	var replay bool
	if err := p.guard(ctx, func() error {
		_, exists, err := readCommittedReceipt(v, r.Options["request-id"])
		replay = exists
		return err
	}); err != nil || replay {
		return nil
	}
	r.Body = copyObject(r.Body)
	if def := Find(r.Action); r.hasAbbreviatedReferences(def) {
		if state.resolveRequestReferences(ctx, def, &r) != nil {
			return nil
		}
	}
	candidate := &preparedWrite{base: state}
	var lookup ContextLookup
	if token := r.Options["context"]; token != "" && state.usesContext(r) {
		key := hash(token)
		if err := p.guard(ctx, func() error {
			payload, exists, err := readCommittedContext(v, key)
			if exists {
				candidate.run = payload.RunID
				lookup = mapContextLookup(map[string]string{key: payload.RunID})
			}
			return err
		}); err != nil {
			return nil
		}
	}
	candidate.events, candidate.result, candidate.credential, candidate.condition = state.prepare(r, lookup)
	candidate.ready = true
	return candidate
}

// Only an append to the observed file is eligible for incremental replay.
// Recovery, replacement and incomplete frames use the normal mutation loader.
func (w *preparedWrite) refresh(ctx context.Context, info taskStorageInfo) (valid, changed bool) {
	if w == nil || info.V3 == nil {
		return false, false
	}
	p := w.base.observation
	if !sameTaskStorageResolution(p.info, info) {
		return false, false
	}
	now, err := readInfo(info.V3.WAL)
	if err != nil || !os.SameFile(now, p.wal) || now.Size() < p.wal.Size() {
		return false, false
	}
	if _, pending, err := readPendingManifest(*info.V3); err != nil || pending {
		return false, false
	}
	snapshot, err := readInfo(info.V3.Snapshot)
	if err != nil || !os.SameFile(snapshot, p.snapshot) || snapshot.Size() != p.snapshot.Size() || !snapshot.ModTime().Equal(p.snapshot.ModTime()) {
		return false, false
	}
	if now.Size() == p.wal.Size() {
		return now.ModTime().Equal(p.wal.ModTime()), false
	}
	tail, err := scanWAL(info.V3.WAL, p.wal.Size(), true)
	if err != nil || tail.IncompleteTail || tail.ValidOffset != now.Size() {
		return false, false
	}
	if _, _, err := applyReadFrames(ctx, *info.V3, w.base, tail.Frames, w.base.Revision, readFrameReceipt); err != nil {
		return false, false
	}
	p.wal, p.frames = now, p.frames+len(tail.Frames)
	w.ready = false
	return true, true
}
