package remoterun

import (
	"slices"
)

const (
	// unseenLimit is how much output waits for the other side.
	unseenLimit = 8 << 20
	// pieceSize is the size of one message with output.
	pieceSize = 32 << 10
)

// outbox holds output until the other side has it. Offsets count the output of
// all places together.
type outbox struct {
	pieces []piece
	// first is the offset of the oldest output that is here, and end the one
	// after the newest.
	first, end int64
}

func (o *outbox) full() bool { return o.end-o.first >= unseenLimit }

// add appends output. Small pieces for the same place become one.
func (o *outbox) add(to uint8, data []byte) {
	for len(data) > 0 {
		last := len(o.pieces) - 1
		if last < 0 || o.pieces[last].To != to || len(o.pieces[last].Data) == cap(o.pieces[last].Data) {
			o.pieces = append(o.pieces, piece{To: to, At: o.end, Data: make([]byte, 0, min(pieceSize, max(4<<10, len(data))))})
			last++
		}
		p := &o.pieces[last]
		n := min(len(data), cap(p.Data)-len(p.Data))
		p.Data = append(p.Data, data[:n]...)
		o.end, data = o.end+int64(n), data[n:]
	}
}

// seen drops what the other side has.
func (o *outbox) seen(offset int64) {
	drop := 0
	for drop < len(o.pieces) && o.pieces[drop].At+int64(len(o.pieces[drop].Data)) <= offset {
		drop++
	}
	o.pieces = slices.Delete(o.pieces, 0, drop)
	if o.first = o.end; len(o.pieces) > 0 {
		o.first = o.pieces[0].At
	}
}

// shrink drops the oldest output until the rest is within the limit.
func (o *outbox) shrink() {
	for o.full() {
		o.seen(o.pieces[0].At + int64(len(o.pieces[0].Data)))
	}
}

// after returns the next output from an offset, and the offset where it starts,
// which is later when the output before it is gone.
func (o *outbox) after(offset int64) (piece, bool) {
	offset = max(offset, o.first)
	at, found := slices.BinarySearchFunc(o.pieces, offset, func(p piece, offset int64) int {
		switch {
		case p.At+int64(len(p.Data)) <= offset:
			return -1
		case p.At > offset:
			return 1
		}
		return 0
	})
	if !found {
		return piece{}, false
	}
	p := o.pieces[at]
	return piece{To: p.To, At: offset, Data: p.Data[offset-p.At:]}, true
}
