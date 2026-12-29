package tasks

import (
	"context"
	"os"

	"github.com/jinyongp/devtools/internal/progress"
)

// A speculative transition is usable only for the exact observed WAL and
// execution owner. Receipt replay and recovery always take precedence.
type preparedWrite struct {
	base       *State
	run        string
	events     []Event
	result     Object
	credential string
}

func (s Store) prepareWrite(ctx context.Context, r Request) *preparedWrite {
	defer progress.Measure(ctx, "task.prepare")()
	state, e := s.ReadCurrent(ctx)
	if e != nil || state.Version != JournalVersion || !state.historyComplete || state.checkpoint == nil {
		return nil
	}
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
	candidate.events, candidate.result, candidate.credential, e = state.prepare(r, lookup)
	if e != nil {
		return nil
	}
	return candidate
}

func (w *preparedWrite) current(info taskStorageInfo) bool {
	if w == nil || info.V3 == nil {
		return false
	}
	p := w.base.observation
	if !sameTaskStorageResolution(p.info, info) {
		return false
	}
	now, err := readInfo(info.V3.WAL)
	if err != nil || !os.SameFile(now, p.wal) || now.Size() != p.wal.Size() || !now.ModTime().Equal(p.wal.ModTime()) {
		return false
	}
	if _, pending, err := readPendingManifest(*info.V3); err != nil || pending {
		return false
	}
	snapshot, err := readInfo(info.V3.Snapshot)
	return err == nil && os.SameFile(snapshot, p.snapshot) && snapshot.Size() == p.snapshot.Size() && snapshot.ModTime().Equal(p.snapshot.ModTime())
}
