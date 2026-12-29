package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/platformfs"
)

const historyIndexName = "history-v1.idx"

type eventRange struct{ Offset, Size int64 }

// The index deliberately contains no event bodies or execution credentials.
// Rows are ordered by sequence. Bounds locate the original JSON subrecord,
// so a filtered query never needs to build unrelated task projections.
type historyRow struct {
	eventRange
	ID, At, Action string
	Run            string   `json:",omitempty"`
	Targets        []string `json:",omitempty"`
}

type framePosition struct {
	End      int64
	Revision int
	Request  string `json:",omitempty"`
}

type historyIndex struct {
	Generation string
	Prefix     [sha256.Size]byte
	Frames     []framePosition
	Events     []historyRow
	// Only legacy signatures inferred from receipts require coordination reads.
	Signatures []walFrame `json:",omitempty"`
}

func (h *historyIndex) offset() int64 {
	if len(h.Frames) == 0 {
		return 0
	}
	return h.Frames[len(h.Frames)-1].End
}

func (h *historyIndex) add(f walFrame) error {
	if f.Meta.PreviousRevision != len(h.Events) || h.offset() != f.StartOffset || len(f.Events) != len(f.eventRanges) {
		return errors.New("discontinuous history index")
	}
	h.Frames = append(h.Frames, framePosition{f.EndOffset, f.Meta.FinalRevision, f.Meta.RequestID})
	for i, e := range f.Events {
		r := f.eventRanges[i]
		r.Offset += f.StartOffset + walHeaderSize
		h.Events = append(h.Events, historyRow{r, e.ID, e.At, e.Action, str(e.Data, "run_id"), eventHistoryIDs(e)})
	}
	if f.Receipt != nil && frameNeedsDefinitionSignature(f) {
		h.Signatures = append(h.Signatures, walFrame{Meta: f.Meta, Digest: f.Digest, Receipt: f.Receipt})
	}
	return nil
}

func (h *historyIndex) valid(generation string, size int64) bool {
	if h.Generation != generation || h.offset() > size {
		return false
	}
	var prev int64
	revision := 0
	for _, f := range h.Frames {
		if f.End <= prev || f.Revision < revision || f.Revision > len(h.Events) {
			return false
		}
		for _, r := range h.Events[revision:f.Revision] {
			if r.Offset < prev || r.Size < 1 || r.Size > walEventMaxBytes || r.Offset > f.End-r.Size {
				return false
			}
			prev = r.Offset + r.Size
		}
		prev, revision = f.End, f.Revision
	}
	for _, f := range h.Signatures {
		if f.Receipt == nil || !validCoordinationRef(*f.Receipt) || f.Receipt.Kind != "receipt" || f.Meta.RequestID != f.Receipt.Key {
			return false
		}
	}
	return revision == len(h.Events)
}

func buildHistoryIndex(reader io.Reader, generation string, size int64) ([]byte, error) {
	h := historyIndex{Generation: generation}
	digest := sha256.New()
	scan, err := scanWALStream(io.TeeReader(reader, digest), 0, size, false, h.add)
	if err != nil {
		return nil, err
	}
	if scan.IncompleteTail {
		return nil, errors.New("incomplete WAL prefix")
	}
	copy(h.Prefix[:], digest.Sum(nil))
	body, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	return append(body, sum[:]...), nil
}

// The generation is still private. An accelerator failure cannot invalidate
// a successful restore or require a read-only caller to repair the store.
func indexNewGeneration(v v3Resolution) {
	f, err := platformfs.OpenPrivate(v.WAL, os.O_RDONLY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := privateTaskFileInfo(f)
	if err != nil || info.Size() < 1<<20 {
		return
	}
	body, err := buildHistoryIndex(f, v.Generation, info.Size())
	if err != nil {
		return
	}
	dir, err := platformfs.OpenRoot(v.Root, false)
	if err != nil {
		return
	}
	defer dir.Close()
	_ = dir.WriteFile(context.Background(), historyIndexName, body, true)
}

func (p *readPoint) indexedPrefix(ctx context.Context) *historyIndex {
	v := p.info.V3
	path := filepath.Join(v.Root, historyIndexName)
	var info os.FileInfo
	err := p.guard(ctx, func() error {
		var e error
		info, e = readInfo(path)
		return e
	})
	if err != nil || info.Size() <= sha256.Size || info.Size() > 128<<20 {
		return nil
	}
	r := p.reader(ctx, path, info, 0)
	digest := sha256.New()
	var h historyIndex
	if decodeStoredDocument(io.TeeReader(io.LimitReader(r, info.Size()-sha256.Size), digest), &h) != nil {
		return nil
	}
	var sum [sha256.Size]byte
	if _, err := io.ReadFull(r, sum[:]); err != nil || !bytes.Equal(digest.Sum(nil), sum[:]) || !h.valid(v.Generation, p.wal.Size()) {
		return nil
	}
	// A matching file length or generation is insufficient: verify every
	// indexed source byte. Any mismatch goes through the full WAL validator.
	digest.Reset()
	if _, err := io.CopyN(digest, p.reader(ctx, v.WAL, p.wal, 0), h.offset()); err != nil || !bytes.Equal(digest.Sum(nil), h.Prefix[:]) {
		return nil
	}
	return &h
}

func (p *readPoint) history(ctx context.Context) (*historyIndex, error) {
	if p == nil || p.info.V3 == nil {
		return &historyIndex{}, nil
	}
	h := p.indexedPrefix(ctx)
	if h == nil {
		h = &historyIndex{Generation: p.info.V3.Generation}
	}
	if _, err := p.scan(ctx, h.offset(), h.add); err != nil {
		return nil, err
	}
	for _, f := range h.Signatures {
		err := p.guard(ctx, func() error {
			_, _, e := readFrameReceipt(*p.info.V3, f)
			return e
		})
		if err != nil {
			return nil, err
		}
	}
	return h, ctx.Err()
}
