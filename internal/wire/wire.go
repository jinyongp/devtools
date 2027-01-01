// Package wire sends compressed messages between two devtools processes of the
// same build, so the messages carry no version.
package wire

import (
	"bufio"
	"compress/flate"
	"encoding/gob"
	"errors"
	"io"
)

// Stream is one side of a connection.
type Stream struct {
	plain      *bufio.Writer
	compressed *flate.Writer
	out        *gob.Encoder
	in         *gob.Decoder
}

func New(connection io.ReadWriter) *Stream {
	s := &Stream{plain: bufio.NewWriterSize(connection, 64<<10)}
	// The level is valid, so there is no error.
	s.compressed, _ = flate.NewWriter(s.plain, flate.BestSpeed)
	s.out = gob.NewEncoder(s.compressed)
	s.in = gob.NewDecoder(bufio.NewReaderSize(flate.NewReader(bufio.NewReaderSize(connection, 64<<10)), 64<<10))
	return s
}

// Send adds a message. Flush delivers the messages sent so far.
func (s *Stream) Send(message any) error { return s.out.Encode(message) }

func (s *Stream) Flush() error { return errors.Join(s.compressed.Flush(), s.plain.Flush()) }

// Receive reads the next message into a zero value.
func (s *Stream) Receive(message any) error {
	err := s.in.Decode(message)
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return err
}
