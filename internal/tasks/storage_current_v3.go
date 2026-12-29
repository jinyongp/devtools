package tasks

import (
	"context"
	"errors"
	"os"

	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/storageupgrade"
)

// Reuse only the checkpoint metadata from this request's validated snapshot.
// Execute holds the profile exclusive lock from this load through commit; the
// WAL tail is still scanned before each checkpoint decision. This avoids a
// second decode/checksum of all retained document bodies during one mutation.
type checkpointBasis struct {
	root            string
	walOffset       int64
	lastEventAt     string
	historyComplete bool
}

func applyCurrentFrames(resolution v3Resolution, state *State, frames []walFrame, expectedRevision int) (*State, int, error) {
	return applyReadFrames(context.Background(), resolution, state, frames, expectedRevision, readFrameReceipt)
}

func applyReadFrames(ctx context.Context, resolution v3Resolution, state *State, frames []walFrame, expectedRevision int, readReceipt func(v3Resolution, walFrame) (receiptCoordination, bool, error)) (*State, int, error) {
	for _, frame := range frames {
		if frame.Meta.PreviousRevision != expectedRevision {
			return nil, expectedRevision, errors.New("WAL revision discontinuity")
		}
		var receipt receiptCoordination
		hasReceipt := false
		if frameNeedsDefinitionSignature(frame) && frame.Receipt != nil {
			var err error
			receipt, hasReceipt, err = readReceipt(resolution, frame)
			if err != nil {
				return nil, expectedRevision, err
			}
		}
		for _, event := range frame.Events {
			if err := ctx.Err(); err != nil {
				return nil, expectedRevision, err
			}
			if event.Sequence != state.Revision+1 {
				return nil, expectedRevision, errors.New("WAL event sequence mismatch")
			}
			signature := ""
			if hasReceipt && eventNeedsDefinitionSignature(event) {
				signature = definitionSignatureFromReceipt(event.Action, receipt.Result)
			}
			if err := applyReplayEvent(state, event, signature); err != nil {
				return nil, expectedRevision, err
			}
		}
		if state.Revision != frame.Meta.FinalRevision {
			return nil, expectedRevision, errors.New("WAL final revision mismatch")
		}
		expectedRevision = frame.Meta.FinalRevision
	}
	return state, expectedRevision, nil
}

func loadCurrentFromWAL(resolution v3Resolution) (*State, error) {
	scan, err := scanWAL(resolution.WAL, 0, true)
	if err != nil {
		return nil, err
	}
	state := NewState()
	current, revision, err := applyCurrentFrames(resolution, state, scan.Frames, 0)
	if err != nil {
		return nil, err
	}
	if current.Revision != revision {
		return nil, errors.New("current WAL revision mismatch")
	}
	return current, nil
}

func loadCurrentV3Cached(resolution v3Resolution) (*State, bool, error) {
	snapshot, state, snapshotErr := readMaterializedSnapshot(resolution.Snapshot, resolution.Marker.Profile)
	return loadCurrentV3Snapshot(resolution, snapshot, state, snapshotErr)
}

func loadCurrentV3Snapshot(resolution v3Resolution, snapshot materializedState, state *State, snapshotErr error) (*State, bool, error) {
	if snapshotErr == nil {
		scan, scanErr := scanWAL(resolution.WAL, snapshot.WALOffset, true)
		if scanErr == nil {
			current, revision, applyErr := applyCurrentFrames(resolution, state, scan.Frames, snapshot.Revision)
			if applyErr == nil && current.Revision == revision {
				current.checkpoint = &checkpointBasis{root: resolution.Root, walOffset: snapshot.WALOffset,
					lastEventAt: snapshot.LastEventAt, historyComplete: current.historyComplete}
				needsCheckpoint := scan.IncompleteTail ||
					len(scan.Frames) >= CheckpointMaxFrames ||
					scan.ValidOffset-snapshot.WALOffset >= CheckpointMaxTailBytes
				// Version 1 assessments derive their upgrade baseline from full
				// history. Keep the rare restored-v1 path correct by replaying
				// the WAL from zero until the first real upgrade mutation.
				if current.Version == 1 && current.Revision > 0 {
					full, err := loadCurrentFromWAL(resolution)
					return full, needsCheckpoint, err
				}
				return current, needsCheckpoint, nil
			}
		}
	}
	// The snapshot is an accelerator. A missing/corrupt/stale snapshot does not
	// make a valid WAL unreadable.
	current, err := loadCurrentFromWAL(resolution)
	return current, true, err
}

func loadMutationV3Snapshot(resolution v3Resolution, snapshot materializedState, state *State, snapshotErr error) (*State, bool, error) {
	current, needsCheckpoint, err := loadCurrentV3Snapshot(resolution, snapshot, state, snapshotErr)
	if err != nil || current == nil || current.historyComplete {
		return current, needsCheckpoint, err
	}
	full, replayErr := loadCurrentFromWAL(resolution)
	return full, true, replayErr
}

func loadCurrentV3(resolution v3Resolution) (*State, error) {
	current, _, err := loadCurrentV3Cached(resolution)
	return current, err
}

func (s Store) loadCurrentResolved() (*State, taskStorageInfo, *protocol.Error) {
	info, resolveErr := s.resolveStorage()
	if resolveErr != nil {
		return nil, info, resolveErr
	}
	if info.V3 != nil {
		state, err := loadCurrentV3(*info.V3)
		if err != nil {
			return nil, info, storageErrorAt("load_current", "task_wal", err)
		}
		return state, info, nil
	}
	switch info.Profile.Mode {
	case profilekey.ModeNone:
		return NewState(), info, nil
	case profilekey.ModeLegacy, profilekey.ModeCanonical:
		return nil, info, storageupgrade.Required("tasks")
	default:
		return nil, info, storageError()
	}
}

func (s Store) loadCurrent() (*State, *protocol.Error) {
	state, _, err := s.loadCurrentResolved()
	return state, err
}

func sameTaskStorageResolution(left, right taskStorageInfo) bool {
	if left.Profile.Mode != right.Profile.Mode ||
		left.Profile.CanonicalPath != right.Profile.CanonicalPath ||
		left.Profile.LegacyPath != right.Profile.LegacyPath ||
		left.Profile.IdentityPath != right.Profile.IdentityPath ||
		left.Profile.LegacyStatus != right.Profile.LegacyStatus ||
		left.Profile.Marker != right.Profile.Marker {
		return false
	}
	if left.V3 == nil || right.V3 == nil {
		return left.V3 == nil && right.V3 == nil
	}
	return left.V3.Generation == right.V3.Generation
}

func (s Store) completionState() (*State, *protocol.Error) {
	for attempt := 0; attempt < 2; attempt++ {
		before, beforeErr := s.resolveStorage()
		if beforeErr != nil {
			continue
		}
		var state *State
		var readErr *protocol.Error
		if before.V3 != nil {
			current, err := loadCurrentV3(*before.V3)
			if err != nil {
				continue
			}
			state = current
		} else {
			switch before.Profile.Mode {
			case profilekey.ModeNone:
				state = NewState()
			case profilekey.ModeLegacy, profilekey.ModeCanonical:
				return nil, storageupgrade.Required("tasks")
			default:
				readErr = storageError()
			}
			if readErr != nil {
				continue
			}
		}
		if s.completionHook != nil {
			s.completionHook()
		}
		after, afterErr := s.resolveStorage()
		if afterErr == nil && sameTaskStorageResolution(before, after) {
			return state, nil
		}
	}
	if _, err := os.Lstat(s.Directory); errors.Is(err, os.ErrNotExist) {
		return NewState(), nil
	}
	return nil, storageError()
}

func loadHistoryV3(resolution v3Resolution) (*State, error) {
	scan, err := scanWAL(resolution.WAL, 0, true)
	if err != nil {
		return nil, err
	}
	state, revision, err := applyCurrentFrames(resolution, NewState(), scan.Frames, 0)
	if err != nil {
		return nil, err
	}
	if state.Revision != revision {
		return nil, errors.New("history WAL revision mismatch")
	}
	return state, nil
}

func (s Store) loadHistory() (*State, *protocol.Error) {
	info, resolveErr := s.resolveStorage()
	if resolveErr != nil {
		return nil, resolveErr
	}
	if info.V3 != nil {
		state, err := loadHistoryV3(*info.V3)
		if err != nil {
			return nil, storageErrorAt("load_history", "task_wal", err)
		}
		return state, nil
	}
	switch info.Profile.Mode {
	case profilekey.ModeNone:
		return NewState(), nil
	case profilekey.ModeLegacy, profilekey.ModeCanonical:
		return nil, storageupgrade.Required("tasks")
	default:
		return nil, storageError()
	}
}
