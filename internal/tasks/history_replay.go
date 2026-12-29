package tasks

import (
	"context"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/protocol"
)

// Validate the captured source, but only project through the chosen commit.
// Metadata frames can have no events and must not advance a revision.
func (s Store) readRevision(ctx context.Context, revision int) (*State, *protocol.Error) {
	p, e := s.capturePoint(ctx, maintenance.ProfileQuery)
	if e != nil {
		return nil, e
	}
	h, err := p.history(ctx)
	if err != nil {
		return nil, historyFailure(ctx, err)
	}
	if revision <= 0 || revision > len(h.Events) {
		return nil, failure("invalid_argument", "Choose an existing positive profile revision.")
	}
	var end int64
	for i, f := range h.Frames {
		if f.Revision < revision {
			continue
		}
		if f.Revision == revision {
			end = f.End
			for _, next := range h.Frames[i+1:] {
				if next.Revision == revision {
					continue
				}
				if f.Request == next.Request {
					end = 0
				}
				break
			}
		}
		break
	}
	if end == 0 {
		return nil, failure("revision_not_committed", "Choose the final revision of this atomic request.")
	}
	state := NewState()
	_, err = scanWALStream(p.reader(ctx, p.info.V3.WAL, p.wal, 0), 0, end, false, func(f walFrame) error {
		return p.apply(ctx, state, f)
	})
	if err != nil {
		return nil, historyFailure(ctx, err)
	}
	if state.Revision != revision {
		return nil, corruptStorage("validate_wal_revision", "task_wal")
	}
	return state, nil
}

func (s *State) exportEvents(ctx context.Context, ids map[string]bool) ([]Event, *protocol.Error) {
	h, err := s.observation.history(ctx)
	if err != nil {
		return nil, historyFailure(ctx, err)
	}
	if len(h.Events) != s.Revision {
		return nil, corruptStorage("validate_wal_revision", "task_wal")
	}
	events := []Event{}
	reader := eventReader{point: s.observation}
	for _, row := range h.Events {
		if ctx.Err() != nil {
			return nil, protocol.ContextError(ctx.Err())
		}
		if !row.touches(ids) {
			continue
		}
		event, err := reader.event(ctx, row)
		if err != nil {
			return nil, historyFailure(ctx, err)
		}
		events = append(events, event)
	}
	return events, nil
}
