// Package mux carries several independent streams over one connection between
// two devtools processes of the same build. A stream whose reader waits for
// something else does not hold up the others.
package mux

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	// window is how much one side sends before the other one has read it. It
	// fills a fast connection over a long distance.
	window = 4 << 20
	// largest is the size of the data in one frame. Small frames let streams
	// take turns.
	largest = 32 << 10
	header  = 9
)

// Kinds of frames. Each has the number of its stream and a size.
const (
	opens byte = iota
	// carries has data of the given size.
	carries
	// allows lets the other side send as much more.
	allows
	// ends tells that no more data follows.
	ends
	// stops tells that nobody reads the stream any more.
	stops
	// beats tells that the sender is still there, and rests that nothing comes
	// until the next beat. They belong to no stream.
	beats
	rests
)

// ErrClosed reports a stream that the other side does not read any more.
var ErrClosed = errors.New("the other side closed the stream")

// Connection carries the streams.
type Connection struct {
	// frames go to the only goroutine that writes, which can get stuck.
	frames chan frame

	mu      sync.Mutex
	streams map[uint32]*Stream
	last    uint32
	opened  chan *Stream
	done    chan struct{}
	err     error
	// heard is when something arrived, and resting is set after the other side
	// told that it rests, or this one did.
	heard   time.Time
	resting bool
	// beating keeps the order of beats and rests.
	beating sync.Mutex
}

type frame struct {
	data    []byte
	written chan struct{}
}

// New starts to read the connection. Only one side may open streams.
func New(connection io.ReadWriter) *Connection {
	c := &Connection{frames: make(chan frame), streams: map[uint32]*Stream{}, opened: make(chan *Stream, 16), done: make(chan struct{})}
	go c.read(connection)
	go c.write(connection)
	return c
}

// Beat tells the other side regularly that this one is there.
func (c *Connection) Beat(every time.Duration) {
	go func() {
		for {
			select {
			case <-c.done:
				return
			case <-time.After(every):
			}
			c.beating.Lock()
			c.mu.Lock()
			resting := c.resting
			c.mu.Unlock()
			if !resting {
				_ = c.send(beats, 0, 0, nil)
			}
			c.beating.Unlock()
		}
	}()
}

// Rest stops the beat, because this process is about to stop, and Wake starts it
// again.
func (c *Connection) Rest() { c.rest(true, rests) }

func (c *Connection) Wake() { c.rest(false, beats) }

func (c *Connection) rest(resting bool, kind byte) {
	c.beating.Lock()
	defer c.beating.Unlock()
	c.mu.Lock()
	c.resting = resting
	c.mu.Unlock()
	_ = c.send(kind, 0, 0, nil)
}

// Watch ends the connection when the other side is silent for longer than limit.
// Without that, a side that lost its network would be missed only hours later.
// One that did not say anything yet can take longer.
func (c *Connection) Watch(limit time.Duration) {
	began := time.Now()
	go func() {
		for {
			select {
			case <-c.done:
				return
			case <-time.After(limit / 10):
			}
			c.mu.Lock()
			silent := !c.resting && time.Since(c.heard) > limit
			if c.heard.IsZero() {
				silent = time.Since(began) > 20*limit
			}
			c.mu.Unlock()
			if silent {
				c.fail(errors.New("the other side is silent"))
			}
		}
	}()
}

// Stream is one of the streams. It can be read and written at the same time.
type Stream struct {
	connection *Connection
	number     uint32

	// The lock of the connection guards the rest.
	changed *sync.Cond
	// unread is what arrived, and consumed what was read but not yet allowed
	// again.
	unread   []byte
	consumed int
	// allowed is how much the other side accepts.
	allowed int
	// ended is set when nothing more arrives, stopped when nobody reads there,
	// and closed when nobody reads here.
	ended, stopped, closed bool
}

func (c *Connection) stream(number uint32) *Stream {
	s := &Stream{connection: c, number: number, allowed: window}
	s.changed = sync.NewCond(&c.mu)
	c.streams[number] = s
	return s
}

// Open starts a stream.
func (c *Connection) Open() (*Stream, error) {
	c.mu.Lock()
	if c.err != nil {
		defer c.mu.Unlock()
		return nil, c.err
	}
	c.last++
	s := c.stream(c.last)
	c.mu.Unlock()
	return s, c.send(opens, s.number, 0, nil)
}

// Accept returns the next stream that the other side opened. It ends with the
// connection.
func (c *Connection) Accept() (*Stream, error) {
	select {
	case s := <-c.opened:
		return s, nil
	case <-c.done:
		return nil, c.Err()
	}
}

// Done is closed when the connection ended.
func (c *Connection) Done() <-chan struct{} { return c.done }

// Err tells why the connection ended.
func (c *Connection) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *Connection) send(kind byte, number uint32, size int, data []byte) error {
	head := make([]byte, header, header+len(data))
	head[0] = kind
	binary.BigEndian.PutUint32(head[1:], number)
	binary.BigEndian.PutUint32(head[5:], uint32(size))
	f := frame{data: append(head, data...), written: make(chan struct{})}
	select {
	case c.frames <- f:
	case <-c.done:
		return c.Err()
	}
	select {
	case <-f.written:
		return nil
	case <-c.done:
	}
	select {
	case <-f.written:
		// It was written just before the end.
		return nil
	default:
		return c.Err()
	}
}

func (c *Connection) write(out io.Writer) {
	for {
		select {
		case f := <-c.frames:
			if _, err := out.Write(f.data); err != nil {
				c.fail(err)
				return
			}
			close(f.written)
		case <-c.done:
			return
		}
	}
}

func (c *Connection) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	c.err = err
	close(c.done)
	for _, s := range c.streams {
		s.changed.Broadcast()
	}
}

// read never waits for a reader of a stream, because the other side sends no
// more than it may.
func (c *Connection) read(in io.Reader) {
	head := make([]byte, header)
	for {
		if _, err := io.ReadFull(in, head); err != nil {
			c.fail(err)
			return
		}
		kind, number, size := head[0], binary.BigEndian.Uint32(head[1:]), int(binary.BigEndian.Uint32(head[5:]))
		c.mu.Lock()
		c.heard = time.Now()
		if kind == beats || kind == rests {
			c.resting = kind == rests
		}
		c.mu.Unlock()
		if kind == beats || kind == rests {
			continue
		}
		var data []byte
		if kind == carries {
			if size > largest {
				c.fail(fmt.Errorf("the other side sent a frame of %d bytes", size))
				return
			}
			data = make([]byte, size)
			if _, err := io.ReadFull(in, data); err != nil {
				c.fail(err)
				return
			}
		}
		if kind == opens {
			c.mu.Lock()
			s := c.stream(number)
			c.mu.Unlock()
			select {
			case c.opened <- s:
			case <-c.done:
				return
			}
			continue
		}
		if err := c.take(kind, number, size, data); err != nil {
			c.fail(err)
			return
		}
	}
}

func (c *Connection) take(kind byte, number uint32, size int, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.streams[number]
	if s == nil {
		// It was closed on this side.
		return nil
	}
	switch kind {
	case carries:
		if s.closed {
			return nil
		}
		if len(s.unread)+s.consumed+size > window {
			return errors.New("the other side sent more than it may")
		}
		s.unread = append(s.unread, data...)
	case allows:
		s.allowed += size
	case ends:
		s.ended = true
	case stops:
		s.stopped = true
	default:
		return fmt.Errorf("the other side sent an unknown frame %d", kind)
	}
	s.changed.Broadcast()
	s.forget()
	return nil
}

// forget drops a stream that both sides are done with.
func (s *Stream) forget() {
	if s.closed && (s.ended || s.stopped) {
		delete(s.connection.streams, s.number)
	}
}

func (s *Stream) Read(b []byte) (int, error) {
	c := s.connection
	c.mu.Lock()
	for len(s.unread) == 0 && !s.ended && !s.closed && c.err == nil {
		s.changed.Wait()
	}
	switch {
	case s.closed:
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	case len(s.unread) > 0:
	case s.ended:
		c.mu.Unlock()
		return 0, io.EOF
	default:
		defer c.mu.Unlock()
		return 0, c.err
	}
	n := copy(b, s.unread)
	if s.unread = s.unread[n:]; len(s.unread) == 0 {
		s.unread = nil
	}
	s.consumed += n
	allow := 0
	if s.consumed >= window/4 && !s.ended {
		allow, s.consumed = s.consumed, 0
	}
	c.mu.Unlock()
	if allow > 0 {
		// A broken connection shows in the next read.
		_ = c.send(allows, s.number, allow, nil)
	}
	return n, nil
}

func (s *Stream) Write(b []byte) (int, error) {
	c, written := s.connection, 0
	for len(b) > 0 {
		c.mu.Lock()
		for s.allowed == 0 && !s.stopped && !s.closed && c.err == nil {
			s.changed.Wait()
		}
		n, err := min(len(b), s.allowed, largest), c.err
		switch {
		case err != nil:
		case s.closed:
			err = io.ErrClosedPipe
		case s.stopped:
			err = ErrClosed
		}
		if err == nil {
			s.allowed -= n
		}
		c.mu.Unlock()
		if err == nil {
			err = c.send(carries, s.number, n, b[:n])
		}
		if err != nil {
			return written, err
		}
		written, b = written+n, b[n:]
	}
	return written, nil
}

// CloseWrite tells the other side that no more data follows.
func (s *Stream) CloseWrite() error { return s.connection.send(ends, s.number, 0, nil) }

// Close ends both directions.
func (s *Stream) Close() error {
	c := s.connection
	c.mu.Lock()
	if s.closed {
		c.mu.Unlock()
		return nil
	}
	s.closed, s.unread = true, nil
	s.changed.Broadcast()
	s.forget()
	c.mu.Unlock()
	return errors.Join(c.send(ends, s.number, 0, nil), c.send(stops, s.number, 0, nil))
}
