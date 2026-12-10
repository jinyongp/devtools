// Package dockermode runs the long-lived services of a Docker mode project
// inside the official image and reports whether they are serving.
package dockermode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

// Fixed paths inside the official image. The control socket lives on the
// control volume that the devtools service mounts; the serve socket stays in
// the container's own runtime directory.
const (
	ControlSocket = "/run/dvt-control/control.sock"
	ServeSocket   = "/run/dvt-serve/serve.sock"
)

// Roles name the two long-lived services.
const (
	RoleServe      = "serve"
	RoleController = "controller"
)

// Status is what a running service reports on its socket. A successful
// connection is the readiness signal: a stale socket file left by a stopped
// or killed process refuses connections, so no record can claim readiness
// for a process that is gone.
type Status struct {
	Role      string    `json:"role"`
	Version   string    `json:"version"`
	Commit    string    `json:"commit"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

const probeTimeout = 2 * time.Second

// Serve listens on path until ctx ends and answers every connection with
// status. An exclusive lock next to the socket decides ownership: only the
// holder may replace a stale socket file or remove the socket on exit, so a
// second instance can neither take over nor unlink a live socket.
func Serve(ctx context.Context, path string, status Status, ready func()) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	unlock, err := lockSocket(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("%s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		return err
	}
	// Closing a Go Unix listener unlinks its path; the lock is still held.
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()
	body, err := json.Marshal(status)
	if err != nil {
		_ = listener.Close()
		return err
	}
	body = append(body, '\n')
	if ready != nil {
		ready()
	}
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func() {
			defer conn.Close()
			_ = conn.SetWriteDeadline(time.Now().Add(probeTimeout))
			_, _ = conn.Write(body)
		}()
	}
}

// ErrAlreadyServing reports that another process answers on the socket.
var ErrAlreadyServing = errors.New("another process is already serving on this socket")

// Probe connects to a service socket and reads its status.
func Probe(ctx context.Context, path string) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return Status{}, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(deadline)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return Status{}, err
	}
	var status Status
	if err := json.Unmarshal(line, &status); err != nil {
		return Status{}, err
	}
	return status, nil
}
