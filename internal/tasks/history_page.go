package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/collectionquery"
	"github.com/jinyongp/devtools/internal/protocol"
)

func (row historyRow) touches(ids map[string]bool) bool {
	for _, id := range row.Targets {
		if ids[id] {
			return true
		}
	}
	return false
}

// Keep a bounded set of WAL windows. Equal timestamps can make ID ordering
// very different from file order. An event may straddle multiple windows.
type eventReader struct {
	point   *readPoint
	windows [32]struct {
		offset int64
		data   []byte
	}
}

func (r *eventReader) raw(ctx context.Context, row historyRow) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	const size = 1 << 20
	p := r.point
	at, left := row.Offset, row.Size
	var buf []byte
	for left > 0 {
		base := at / size * size
		window := &r.windows[base/size%int64(len(r.windows))]
		if window.data == nil || window.offset != base {
			n := min(int64(size), p.wal.Size()-base)
			if n <= 0 {
				return nil, io.ErrUnexpectedEOF
			}
			// Chunks being serialized may still point at the previous window.
			block := make([]byte, n)
			if _, err := io.ReadFull(&pointReader{ctx, p, p.info.V3.WAL, p.wal, base}, block); err != nil {
				return nil, err
			}
			window.data, window.offset = block, base
		}
		count := min(left, int64(len(window.data))-(at-base))
		if count <= 0 {
			return nil, io.ErrUnexpectedEOF
		}
		part := window.data[at-base : at-base+count]
		if count == row.Size {
			return part, nil
		}
		buf = append(buf, part...)
		at += count
		left -= count
	}
	return buf, nil
}

func (r *eventReader) event(ctx context.Context, row historyRow) (Event, error) {
	var e Event
	data, err := r.raw(ctx, row)
	if err != nil {
		return e, err
	}
	if err = decodeStoredDocument(bytes.NewReader(data), &e); err != nil {
		return e, err
	}
	if e.ID != row.ID || e.Action != row.Action || e.At != row.At {
		return e, errors.New("invalid history position")
	}
	return e, nil
}

func historyFailure(ctx context.Context, err error) *protocol.Error {
	if ctx.Err() != nil {
		return protocol.ContextError(ctx.Err())
	}
	if errors.Is(err, errReadChanged) {
		return failure("revision_conflict", "History changed while reading. Retry the query.")
	}
	var condition *protocol.Error
	if errors.As(err, &condition) {
		return condition
	}
	return storageErrorAt("load_history", "task_wal", err)
}

type eventOrder struct {
	index int
	at    time.Time
}

func (h *historyIndex) selectRows(ctx context.Context, q Query, match func(historyRow) bool) ([]eventOrder, *protocol.Error) {
	d := NavigationDefinition(q.Command)
	parsed, err := collectionquery.Parse(d, q.Options, q.ListOptions)
	if err != nil {
		return nil, failure("invalid_argument", err.Error()+".")
	}
	filter := len(parsed.Filters) > 0 || parsed.Search != "" || parsed.Since != nil || parsed.Until != nil
	rows := make([]eventOrder, 0)
	for i, row := range h.Events {
		if ctx.Err() != nil {
			return nil, protocol.ContextError(ctx.Err())
		}
		if !match(row) {
			continue
		}
		if filter && !collectionquery.Matches(map[string]any{"action": row.Action, "occurred_at": row.At}, d, parsed) {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, row.At)
		rows = append(rows, eventOrder{i, at})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		order := a.at.Compare(b.at)
		if a.at.IsZero() || b.at.IsZero() {
			order = strings.Compare(h.Events[a.index].At, h.Events[b.index].At)
		}
		if order == 0 {
			return h.Events[a.index].ID < h.Events[b.index].ID
		}
		if parsed.Order == "desc" {
			return order > 0
		}
		return order < 0
	})
	return rows, nil
}

func (store Store) historyPage(ctx context.Context, q Query, out Object, s *State, limit int, match func(historyRow) bool) (Object, *protocol.Error) {
	h, err := s.observation.history(ctx)
	if err != nil {
		return nil, historyFailure(ctx, err)
	}
	if len(h.Events) != s.Revision {
		return nil, corruptStorage("validate_wal_revision", "task_wal")
	}
	rows, e := h.selectRows(ctx, q, match)
	if e != nil {
		return nil, e
	}
	reader := eventReader{point: s.observation}
	first := make([]any, min(limit, len(rows)))
	for i := range first {
		event, err := reader.event(ctx, h.Events[rows[i].index])
		if err != nil {
			return nil, historyFailure(ctx, err)
		}
		first[i] = event
	}
	var sourceErr error
	result, e := store.pageSource(ctx, q, out, first, len(rows), func(start, end int) ([]any, error) {
		items := make([]any, 0, end-start)
		for _, row := range rows[start:end] {
			// This range was validated as a public event by scanWALStream.
			// Receipt and execution-context subrecords are never indexed.
			raw, err := reader.raw(ctx, h.Events[row.index])
			if err != nil {
				sourceErr = err
				return nil, err
			}
			items = append(items, raw)
		}
		return items, nil
	})
	if sourceErr != nil {
		return nil, historyFailure(ctx, sourceErr)
	}
	return result, e
}
