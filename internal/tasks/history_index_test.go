package tasks

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jinyongp/devtools/internal/maintenance"
)

func TestHistoryIndexIsOptionalAndBoundToSource(t *testing.T) {
	s, w, task, _ := currentFixture(t)
	call(t, s, "workstream.edited", w, editBody(Object{"op": "task.update", "id": task, "value": Object{"description": "change"}}))
	ctx := context.Background()
	point := func() *readPoint {
		p, e := s.capturePoint(ctx, maintenance.ProfileQuery)
		if e != nil {
			t.Fatal(e)
		}
		return p
	}
	p := point()
	v := p.info.V3
	body, err := os.ReadFile(v.WAL)
	if err != nil {
		t.Fatal(err)
	}
	index, err := buildHistoryIndex(bytes.NewReader(body), v.Generation, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(v.Root, historyIndexName)
	write := func(b []byte) {
		if err := writePrivateFixture(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(index)
	if p.indexedPrefix(ctx) == nil {
		t.Fatal("valid prefix rejected")
	}
	call(t, s, "task.add", "", Object{"title": "after index"})
	p = point()
	all, err := p.history(ctx)
	if err != nil || p.indexedPrefix(ctx) == nil {
		t.Fatal("new tail rejected", err)
	}
	full, e := s.Read(ctx)
	if e != nil || len(full.Events) != len(all.Events) {
		t.Fatal("missing tail", e)
	}
	for i, r := range all.Events {
		var ev Event
		buf := make([]byte, r.Size)
		if _, err := (&pointReader{ctx, p, v.WAL, p.wal, r.Offset}).Read(buf); err != nil {
			t.Fatal(err)
		}
		if err := decodeStoredDocument(bytes.NewReader(buf), &ev); err != nil || ev.ID != full.Events[i].ID || !slices.Equal(r.Targets, eventHistoryIDs(ev)) {
			t.Fatal("wrong event range", i, err)
		}
	}
	write(index[:len(index)-10])
	rebuilt, err := p.history(ctx)
	if err != nil || !sameJSON(all.Events, rebuilt.Events) {
		t.Fatal("corrupt index changed results", err)
	}
	if got, _ := os.Stat(path); got.Size() != int64(len(index)-10) {
		t.Fatal("query repaired index")
	}
	write(index)
	f, err := os.OpenFile(v.WAL, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte{body[walHeaderSize+6] ^ 1}, walHeaderSize+6)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := point().history(ctx); err == nil {
		t.Fatal("index hid corrupt WAL")
	}
}
