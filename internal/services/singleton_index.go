package services

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

type executionMembership struct {
	Count int      `json:"count"`
	IDs   [32]byte `json:"ids"`
}

func (m *executionMembership) add(id string) {
	m.Count++
	for i, b := range sha256.Sum256([]byte(id)) {
		m.IDs[i] ^= b
	}
}

type singletonIndex struct {
	Version         int                 `json:"version"`
	Membership      executionMembership `json:"membership"`
	Scopes          map[string][]string `json:"scopes"`
	DeferredHistory bool                `json:"deferred_history,omitempty"`
}

func (s Store) singletonIndexPath() string {
	return filepath.Join(s.root(), ".singleton-index.json")
}

func (s Store) readSingletonIndex() (singletonIndex, bool) {
	var index singletonIndex
	err := tasks.ReadPrivate(s.singletonIndexPath(), &index)
	return index, err == nil && index.Version == 1 && index.Scopes != nil
}

// Membership lets upgraded clients detect a legacy publication or a crash
// between publishing an execution and indexing it. Only names are read here.
func (s Store) executionMembership(ctx context.Context) (executionMembership, *protocol.Error) {
	var membership executionMembership
	dir, err := os.Open(s.root())
	if err != nil {
		return membership, storageErrorAt("open_execution_index_directory", err)
	}
	defer dir.Close()
	for {
		if err := ctx.Err(); err != nil {
			return membership, protocol.ContextError(err)
		}
		names, err := dir.Readdirnames(1024)
		for _, name := range names {
			if validID(name) {
				membership.add(name)
			}
		}
		if errors.Is(err, io.EOF) {
			return membership, nil
		}
		if err != nil {
			return membership, storageErrorAt("read_execution_index_membership", err)
		}
	}
}

func singletonCandidate(r Record) bool {
	return r.EndedAt == nil || r.State == "interrupted"
}

func (index *singletonIndex) add(r Record) {
	key := singletonIdentity(r.Profile, r.Directory, r.Command)
	index.Scopes[key] = append(index.Scopes[key], r.ID)
}

// The caller owns the publication lock shared with previous launchers.
func (s Store) singletonIndexHeld(ctx context.Context, mayDeferHistory bool) (singletonIndex, *protocol.Error) {
	index, valid := s.readSingletonIndex()
	membership, err := s.executionMembership(ctx)
	if err != nil {
		return singletonIndex{}, err
	}
	if valid && index.Membership == membership && (mayDeferHistory || !index.DeferredHistory) {
		return index, nil
	}
	defer progress.Begin(ctx, "Indexing existing execution records")()
	index = singletonIndex{Version: 1, Membership: membership, Scopes: map[string][]string{}}
	if err := s.indexExistingExecutions(ctx, &index, mayDeferHistory); err != nil {
		return singletonIndex{}, err
	}
	if err := tasks.WritePrivateContext(ctx, s.singletonIndexPath(), index); err != nil {
		if condition := protocol.ContextError(ctx.Err()); condition != nil {
			return singletonIndex{}, condition
		}
		return singletonIndex{}, storageErrorAt("publish_execution_index", err)
	}
	return index, nil
}

// Legacy records are independent. Keep file I/O bounded and publish only a
// complete result after all records and archive proofs have been checked.
func (s Store) indexExistingExecutions(ctx context.Context, index *singletonIndex, mayDeferHistory bool) *protocol.Error {
	entries, err := os.ReadDir(s.root())
	if err != nil {
		return storageErrorAt("enumerate_execution_records", err)
	}
	if mayDeferHistory {
		ended := s.completionEndedIDs()
		entries = slices.DeleteFunc(entries, func(entry os.DirEntry) bool {
			_, knownEnded := ended[entry.Name()]
			index.DeferredHistory = index.DeferredHistory || knownEnded
			return knownEnded
		})
	}
	inspect, closeInspector, condition := s.openIndexInspector(ctx)
	if condition != nil {
		return condition
	}
	defer closeInspector()
	const maxWorkers = 12
	const minBatch = 256
	batchSize := max(minBatch, (len(entries)+maxWorkers-1)/maxWorkers)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var workers sync.WaitGroup
	var mu sync.Mutex
	var holes []string
	for batch := range slices.Chunk(entries, batchSize) {
		workers.Go(func() {
			var candidates []Record
			missing, err := scanRecordEntries(ctx, batch, inspect, func(r Record) {
				if singletonCandidate(r) {
					candidates = append(candidates, r)
				}
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil && condition == nil {
				condition = err
				cancel()
			}
			holes = append(holes, missing...)
			for _, r := range candidates {
				index.add(r)
			}
		})
	}
	workers.Wait()
	if condition != nil {
		return condition
	}
	return s.verifyArchiveHoles(ctx, holes)
}

func (s Store) singletonMetadata(ctx context.Context, profile, directory, command string) ([]Record, *protocol.Error) {
	records, _, err := s.scopedSingletonMetadata(ctx, profile, directory, command, false)
	return records, err
}

func (s Store) scopedSingletonMetadata(ctx context.Context, profile, directory, command string, mayDeferHistory bool) ([]Record, bool, *protocol.Error) {
	release, err := s.LockPublication(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	index, err := s.singletonIndexHeld(ctx, mayDeferHistory)
	if err != nil {
		return nil, false, err
	}
	key := singletonIdentity(profile, directory, command)
	ids := index.Scopes[key]
	records := make([]Record, 0, len(ids))
	remaining := make([]string, 0, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, false, protocol.ContextError(err)
		}
		stored, err := s.inspectLocalRecord(ctx, id, true)
		if err != nil {
			return nil, false, err
		}
		switch stored.State {
		case executionArchived:
			continue
		case executionHole:
			if _, err := s.ArchivedOwner(ctx, id); err != nil {
				return nil, false, err
			}
			continue
		case executionActive:
			r := stored.Record
			if r.Profile != profile || r.Directory != directory || r.Command != command {
				return nil, false, storageErrorAt("verify_execution_index_scope", nil)
			}
			if singletonCandidate(r) {
				remaining = append(remaining, id)
				records = append(records, r)
			}
		default:
			return nil, false, storageErrorAt("verify_indexed_execution", nil)
		}
	}
	if len(remaining) != len(ids) {
		if len(remaining) == 0 {
			delete(index.Scopes, key)
		} else {
			index.Scopes[key] = remaining
		}
		_ = tasks.WritePrivateContext(ctx, s.singletonIndexPath(), index)
	}
	sort.Slice(records, func(i, j int) bool {
		a, b := records[i], records[j]
		if a.CreatedAt.Equal(b.CreatedAt) {
			return a.ID < b.ID
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})
	return records, index.DeferredHistory, nil
}

// Called under the publication lock after the new directory is visible.
func (s Store) indexPublishedExecution(ctx context.Context, r Record) {
	index, valid := s.readSingletonIndex()
	if !valid {
		return
	}
	index.Membership.add(r.ID)
	if singletonCandidate(r) {
		index.add(r)
	}
	// A failed update leaves a membership mismatch for the next reader.
	_ = tasks.WritePrivateContext(ctx, s.singletonIndexPath(), index)
}

func (s Store) PrepareSingletonIndex(ctx context.Context) *protocol.Error {
	release, err := s.LockPublication(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = s.singletonIndexHeld(ctx, true)
	return err
}
