package remoterun

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// standing is where a command is. It does not depend on a connection.
type standing string

const (
	// absent is a command that does not exist, or whose result arrived.
	absent standing = "absent"
	// preparing is a command that did not start yet.
	preparing standing = "preparing"
	running   standing = "running"
	// ended is a command whose result nobody has yet.
	ended standing = "ended"
	// unknown is a command that started and that no process holds any more.
	unknown standing = "unknown"
)

// traces are what a command leaves in its directory.
type traces struct {
	// exists is set while there is a directory.
	exists bool
	// begun is set once the command starts, and finished with its exit code.
	begun, finished bool
	// held is set while a process holds the command.
	held bool
}

func (t traces) standing() standing {
	switch {
	case !t.exists:
		return absent
	case !t.begun:
		return preparing
	case t.finished:
		return ended
	case t.held:
		return running
	}
	return unknown
}

// traces reads what is known about a command.
func (h home) traces(ctx context.Context, run string) (traces, record) {
	directory := h.run(run)
	if _, err := os.Lstat(directory); err != nil {
		return traces{}, record{}
	}
	// The lock comes first. A process that ends in between wrote the rest before.
	t := traces{exists: true, held: !free(ctx, filepath.Join(directory, "lock"))}
	_, err := os.Lstat(filepath.Join(directory, begunName))
	t.begun = err == nil
	known, err := readRecord(directory)
	t.finished = err == nil && known.Ended
	return t, known
}

// begunName is a file that settles whether a command starts. Only one process
// can create it: the one that starts the command, or one that prevents it.
const begunName = "begun"

func claim(directory string) error {
	file, err := os.OpenFile(filepath.Join(directory, begunName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return file.Close()
}

// reachWait is how long a process that holds a command may take to answer.
const reachWait = 10 * time.Second

// reach connects to the process that holds a command. Without one, it returns
// where the command is instead. A command that did not start yet never will.
func (h *host) reach(ctx context.Context, run string) (net.Conn, standing, record, error) {
	directory := h.home.run(run)
	for deadline := time.Now().Add(reachWait); ; {
		t, known := h.home.traces(ctx, run)
		where := t.standing()
		if where == absent {
			return nil, absent, known, nil
		}
		// There is no record before it starts.
		if known.Folder != "" && !strings.HasPrefix(known.Folder, h.sender+"-") {
			return nil, where, known, errors.New("the command belongs to another computer")
		}
		if connection, err := dial(directory); err == nil {
			return connection, where, known, nil
		}
		switch where {
		case preparing:
			if claim(directory) == nil {
				return nil, absent, known, os.RemoveAll(directory)
			}
			// It starts just now, or is gone.
		case ended, unknown:
			if !t.held {
				return nil, where, known, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, where, known, errors.New("the process that holds the command does not answer")
		}
		select {
		case <-ctx.Done():
			return nil, where, known, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// withdraw tells the process that holds a command that it does not start.
func (h home) withdraw(run string) {
	if connection, err := dial(h.run(run)); err == nil {
		_ = writeOpening(connection, opening{Kind: withdrawStream})
		_ = connection.Close()
	}
}

// forget removes commands whose results arrived at the sender.
func (h *host) forget(runs []string) {
	for _, run := range runs {
		if !runID.MatchString(run) {
			continue
		}
		connection, where, _, err := h.reach(h.ctx, run)
		switch {
		case err != nil || where == absent:
		case connection != nil:
			_ = writeOpening(connection, opening{Kind: forgetStream})
			_ = connection.Close()
		default:
			_ = os.RemoveAll(h.home.run(run))
		}
	}
}

// stop ends a command and forgets it, and reports where it was.
func (h *host) stop(run string) (standing, error) {
	connection, where, _, err := h.reach(h.ctx, run)
	switch {
	case err != nil || where == absent:
		return where, err
	case connection == nil:
		return where, os.RemoveAll(h.home.run(run))
	}
	defer connection.Close()
	defer context.AfterFunc(h.ctx, func() { _ = connection.Close() })()
	if err := writeOpening(connection, opening{Kind: stopStream}); err != nil {
		return where, err
	}
	// It closes the connection when the command is gone.
	_, _ = connection.Read(make([]byte, 1))
	return where, h.ctx.Err()
}
