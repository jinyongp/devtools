package foldersync

import (
	"bufio"
	"compress/flate"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// stream sends compressed messages over the connection of the caller. Both
// sides run the same build, so the messages carry no version.
type stream struct {
	plain      *bufio.Writer
	compressed *flate.Writer
	out        *gob.Encoder
	in         *gob.Decoder
}

func newStream(connection io.ReadWriter) *stream {
	s := &stream{plain: bufio.NewWriterSize(connection, 64<<10)}
	// The level is valid, so there is no error.
	s.compressed, _ = flate.NewWriter(s.plain, flate.BestSpeed)
	s.out = gob.NewEncoder(s.compressed)
	s.in = gob.NewDecoder(bufio.NewReaderSize(flate.NewReader(bufio.NewReaderSize(connection, 64<<10)), 64<<10))
	return s
}

func (s *stream) send(message any) error { return s.out.Encode(message) }

func (s *stream) flush() error { return errors.Join(s.compressed.Flush(), s.plain.Flush()) }

func (s *stream) receive(message any) error {
	err := s.in.Decode(message)
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// hello starts an exchange and asks for the state of the remote copy.
type hello struct {
	// State identifies the entries that both sides had after the last exchange.
	State string
	Rules Rules
	// Inputs are ignored paths to send. Outputs are ignored paths to get back.
	Inputs, Outputs []string
}

// state answers hello.
type state struct {
	Failure *failure
	// Waiting is sent first when another exchange of the folder is running.
	Waiting bool
	// Base is sent when the remote copy has another state than the sender.
	Known bool
	Base  Entries
	// Changed and Removed are relative to the base.
	Changed Entries
	Removed []string
	// Inputs and Outputs are the entries at the requested paths that the rules
	// do not select.
	Inputs, Outputs Entries
	// Deleted are outputs that the command deleted.
	Deleted []string
	// Sent are the inputs of earlier exchanges.
	Sent []string
	// Traits tell which names the remote file system can hold.
	Traits traits
}

// fetch asks for the content of files.
type fetch struct{ Paths []string }

// push changes the remote copy. The content of its files follows in order.
type push struct {
	Write  []changeEntry
	Remove []string
	// Whole lists the removed directories that no longer exist at all.
	Whole []string
	// Inputs are written entries that are not part of the common state.
	Inputs []changeEntry
	// RemoveInputs are paths that were sent as inputs and no longer are.
	RemoveInputs []string
	Sent         []string
	// Left are remote paths that the other side cannot hold. They stay out of
	// the common state, or the next exchange would take them for deleted.
	Left []string
}

// done answers push.
type done struct {
	Failure *failure
	State   string
	// Busy are paths that a command changed in the meantime.
	Busy []string
}

// chunk is a part of a file. The last one holds the entry that was sent, which
// differs from the announced one when the file changed in the meantime.
type chunk struct {
	Data    []byte
	Last    bool
	Gone    bool
	Failure *failure
	Entry   Entry
}

// failure carries an error to the other side.
type failure struct{ Path, Message string }

func failureOf(err error) *failure {
	var path *PathError
	if errors.As(err, &path) {
		cause := path.Err
		// The system's message without the absolute path of the remote copy.
		var system *fs.PathError
		if errors.As(cause, &system) {
			cause = system.Err
		}
		return &failure{Path: path.Path, Message: cause.Error()}
	}
	return &failure{Message: err.Error()}
}

func (f *failure) err() error {
	return &PathError{Remote: true, Path: f.Path, Err: errors.New(f.Message)}
}

const chunkSize = 64 << 10

// sendFile sends the current content of a file in a folder.
func (s *stream) sendFile(folder string, e Entry) (Entry, bool, error) {
	file, err := os.Open(filepath.Join(folder, filepath.FromSlash(e.Path)))
	if errors.Is(err, fs.ErrNotExist) {
		return e, false, s.send(chunk{Last: true, Gone: true})
	}
	if err != nil {
		return e, false, &PathError{Path: e.Path, Err: err}
	}
	defer file.Close()
	digest, size, buffer := sha256.New(), int64(0), make([]byte, chunkSize)
	for {
		n, err := io.ReadFull(file, buffer)
		digest.Write(buffer[:n])
		size += int64(n)
		if n > 0 {
			if err := s.send(chunk{Data: buffer[:n]}); err != nil {
				return e, false, err
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return e, false, &PathError{Path: e.Path, Err: err}
		}
	}
	sent := e
	sent.Size = size
	digest.Sum(sent.Digest[:0])
	if sent.Digest != e.Digest {
		info, err := file.Stat()
		if err != nil {
			return e, false, &PathError{Path: e.Path, Err: err}
		}
		sent.Mode, sent.Time = uint16(info.Mode().Perm()), info.ModTime().UnixNano()
	}
	return sent, true, s.send(chunk{Last: true, Entry: sent})
}

// inbox holds received files until all of them arrived.
type inbox struct {
	directory string
	files     map[string]received
	// failed stops storing files. The rest is still read, so that the other side
	// can finish sending and then learn the reason.
	failed error
}

type received struct {
	file  string
	entry Entry
}

func newInbox(directory string) *inbox {
	b := &inbox{files: map[string]received{}}
	b.directory, b.failed = os.MkdirTemp(directory, "incoming-")
	return b
}

func (b *inbox) close() {
	if b.directory != "" {
		_ = os.RemoveAll(b.directory)
	}
}

// receiveFile stores a file and checks its digest. It reports false when the
// file no longer exists on the other side or nothing is stored any more.
func (b *inbox) receiveFile(s *stream, path string, flush bool) (Entry, bool, error) {
	var file *os.File
	if b.failed == nil {
		file, b.failed = os.OpenFile(filepath.Join(b.directory, fmt.Sprint(len(b.files))), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	}
	if file != nil {
		defer file.Close()
	}
	digest, size := sha256.New(), int64(0)
	var part chunk
	for {
		part = chunk{Data: part.Data[:0]}
		if err := s.receive(&part); err != nil {
			return Entry{}, false, err
		}
		if part.Last {
			break
		}
		digest.Write(part.Data)
		size += int64(len(part.Data))
		if b.failed == nil {
			_, b.failed = file.Write(part.Data)
		}
	}
	if part.Failure != nil {
		return Entry{}, false, part.Failure.err()
	}
	if b.failed != nil {
		return Entry{}, false, nil
	}
	if part.Gone {
		b.failed = errors.Join(file.Close(), os.Remove(file.Name()))
		return Entry{}, false, nil
	}
	e := part.Entry
	if e.Path != path || e.Kind != File || e.Size != size || [sha256.Size]byte(digest.Sum(nil)) != e.Digest {
		return Entry{}, false, errors.New("a received file is damaged")
	}
	if flush {
		b.failed = file.Sync()
	}
	b.failed = errors.Join(b.failed, file.Close())
	b.files[path] = received{file: file.Name(), entry: e}
	return e, b.failed == nil, nil
}

// identity names a list of entries by its content.
func (list Entries) identity() string {
	data, _ := list.MarshalBinary()
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}
