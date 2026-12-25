// Package dockermode runs the long-lived services of a Docker mode project
// inside the official image and reports whether they are serving.
package dockermode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/jinyongp/devtools/internal/dockerlaunch"
)

// Fixed paths inside the official image. The control socket and the control
// status record live on the control volume, which the devtools service mounts
// read-only; the serve socket stays in the container's own runtime directory.
const (
	ControlSocket = "/run/dvt-control/control.sock"
	ControlRecord = "/run/dvt-control/status.json"
	ServeSocket   = "/run/dvt-serve/serve.sock"
)

// Roles name the two long-lived services.
const (
	RoleServe      = "serve"
	RoleController = "controller"
)

// Status is what a running service reports on its socket. A successful
// exchange is the readiness signal: a stale socket file left by a stopped
// or killed process refuses connections, so no record can claim readiness
// for a process that is gone.
type Status struct {
	Role      string     `json:"role"`
	Version   string     `json:"version"`
	Commit    string     `json:"commit"`
	PID       int        `json:"pid"`
	StartedAt time.Time  `json:"started_at"`
	Project   string     `json:"project,omitempty"`
	Directory string     `json:"directory,omitempty"`
	Engine    *Engine    `json:"engine,omitempty"`
	Condition *Condition `json:"condition,omitempty"`
}

// Request is one line a client sends. Project names the Compose project the
// client belongs to; a service bound to another project refuses it. The other
// fields carry a lifecycle operation for the control service.
type Request struct {
	Op         string   `json:"op"`
	Project    string   `json:"project,omitempty"`
	RequestID  string   `json:"request_id,omitempty"`
	Commands   []string `json:"commands,omitempty"`
	NewVolumes []string `json:"new_volumes,omitempty"`
	Tail       int      `json:"tail,omitempty"`
	// Service and Port name the gateway's Compose service and container port.
	Service string `json:"service,omitempty"`
	Port    int    `json:"port,omitempty"`
	// Hosts and PublicKey register that gateway with the shared entrance;
	// without hosts the project leaves it.
	Hosts     []string `json:"hosts,omitempty"`
	PublicKey []byte   `json:"public_key,omitempty"`
	// Wait asks the gateway to answer once it knows about the shared
	// entrance for the configuration as it is now.
	Wait bool `json:"wait,omitempty"`
	// Profile, ProfileID and StorageGeneration name the Devtools profile the
	// request comes from; the control service keeps records per profile.
	// Profile is the storage name and ProfileName the name the user sees;
	// IdentityReadAt is when the client read the identity.
	Profile           string    `json:"profile,omitempty"`
	ProfileName       string    `json:"profile_name,omitempty"`
	ProfileID         string    `json:"profile_id,omitempty"`
	StorageGeneration string    `json:"storage_generation,omitempty"`
	IdentityReadAt    time.Time `json:"identity_read_at,omitzero"`
	// ReadyTimeout is an explicit readiness wait for each started service.
	ReadyTimeout time.Duration `json:"ready_timeout,omitempty"`
	// Inputs are the values the devtools service prepared for each Compose
	// service the request may start; for logs, the values of the service
	// read again to mask its output. They cross only the control socket
	// between the two Devtools containers.
	Inputs map[string]dockerlaunch.Input `json:"inputs,omitempty"`
}

type response struct {
	Status  *Status         `json:"status,omitempty"`
	Refusal *Refusal        `json:"refusal,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Failure *Failure        `json:"failure,omitempty"`
}

// Failure is an operation that ran but could not complete: a broken engine
// condition, a reused request ID, or a project that cannot be prepared. Next
// is the one command that resolves it, when there is one.
type Failure struct {
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Next    []string `json:"next,omitempty"`
}

func (f *Failure) Error() string { return f.Message }

// Handler answers a lifecycle operation. It runs with the service's context,
// not the connection's, so an operation finishes and records its outcome even
// when the client goes away; the client sends the same request ID again to
// read it.
type Handler func(ctx context.Context, request Request) (any, error)

// Operations is what a Handler may be asked for besides status.
// The devtools service answers "gateway" with the state of its HTTPS gateway;
// the control service answers "published" with the gateway's host port and
// "enter" with what the gateway needs to serve through the shared entrance.
var Operations = []string{"up", "restart", "down", "run", "services", "logs", "password", "published", "enter", "gateway"}

// Refusal is returned before any effect when a connection may not use the
// channel.
type Refusal struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (r *Refusal) Error() string { return r.Message }

// A status answer may run the engine checks and `compose config`. Each such
// observation is bounded by StatusTimeout, and a request may wait for the one
// in progress before its own starts; the client waits longer than both, so a
// slow engine is reported live as a condition instead of as a silent
// channel.
const (
	requestTimeout = 2 * time.Second
	StatusTimeout  = 10 * time.Second
	probeTimeout   = 2*StatusTimeout + 5*time.Second
	// requestLimit admits MaxInputs bytes of inputs and the rest of the
	// request.
	requestLimit = MaxInputs + 1<<20
)

// MaxInputs bounds the encoded inputs one request carries, with their
// masking patterns.
const MaxInputs = 2 * dockerlaunch.MaxPayload

// Serve listens on path until ctx ends. Every connection must come from this
// process's UID and name project (when project is set); status is computed
// per request so it reflects the current state, and status must bound its own
// work by StatusTimeout. An exclusive lock next to
// the socket decides ownership: only the holder may replace a stale socket
// file or remove the socket on exit, so a second instance can neither take
// over nor unlink a live socket.
func Serve(ctx context.Context, path, project string, status func(context.Context) Status, handle Handler, ready func()) error {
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
		go answer(ctx, conn.(*net.UnixConn), project, status, handle)
	}
}

func answer(ctx context.Context, conn *net.UnixConn, project string, status func(context.Context) Status, handle Handler) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(requestTimeout))
	reply := func(r response) {
		_ = conn.SetWriteDeadline(time.Now().Add(requestTimeout))
		body, _ := json.Marshal(r)
		_, _ = conn.Write(append(body, '\n'))
	}
	// The socket mode already limits access; the peer check also covers a
	// directory or volume shared with another user.
	if uid, err := peerUID(conn); err != nil || uid != os.Getuid() {
		reply(response{Refusal: &Refusal{Code: "peer_rejected", Message: "The control channel accepts only connections from the service user."}})
		return
	}
	line, err := bufio.NewReader(io.LimitReader(conn, requestLimit)).ReadBytes('\n')
	var request Request
	if err != nil || json.Unmarshal(line, &request) != nil || request.Op != "status" && (handle == nil || !supported(request.Op)) {
		reply(response{Refusal: &Refusal{Code: "invalid_request", Message: "The request is not a supported control channel operation."}})
		return
	}
	// A client in another container always names its project; an empty
	// project is a diagnostic from inside the serving container itself.
	if request.Project != "" && request.Project != project {
		reply(response{Refusal: &Refusal{Code: "project_mismatch", Message: fmt.Sprintf("This channel serves Compose project %q, not %q.", project, request.Project)}})
		return
	}
	if request.Op == "status" {
		current := status(ctx)
		reply(response{Status: &current})
		return
	}
	// A lifecycle operation may wait for images, healthchecks and stops.
	_ = conn.SetDeadline(time.Time{})
	result, err := handle(ctx, request)
	if err != nil {
		var failure *Failure
		if !errors.As(err, &failure) {
			failure = &Failure{Code: "controller_failed", Message: err.Error()}
		}
		reply(response{Failure: failure})
		return
	}
	body, err := json.Marshal(result)
	if err != nil {
		reply(response{Failure: &Failure{Code: "controller_failed", Message: err.Error()}})
		return
	}
	reply(response{Result: body})
}

func supported(op string) bool {
	for _, known := range Operations {
		if op == known {
			return true
		}
	}
	return false
}

// ErrLost reports a request that was sent and never answered, such as when
// the control service stopped: whether it took effect is not known.
var ErrLost = errors.New("the service went away before it answered")

// Call sends a lifecycle operation to the control socket and decodes its
// result into out. It waits as long as ctx allows; a refusal is returned as
// *Refusal, an operation that could not complete as *Failure, and a missing
// answer as ErrLost.
func Call(ctx context.Context, path string, request Request, out any) error {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	body, _ := json.Marshal(request)
	if _, err := conn.Write(append(body, '\n')); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %w", ErrLost, err)
	}
	var r response
	if err := json.Unmarshal(line, &r); err != nil {
		return err
	}
	switch {
	case r.Refusal != nil:
		return r.Refusal
	case r.Failure != nil:
		return r.Failure
	case r.Result == nil:
		return errors.New("the control service answered without a result")
	}
	return json.Unmarshal(r.Result, out)
}

// ErrAlreadyServing reports that another process answers on the socket.
var ErrAlreadyServing = errors.New("another process is already serving on this socket")

// Probe asks a service socket for its status on behalf of project.
func Probe(ctx context.Context, path, project string) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return Status{}, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	body, _ := json.Marshal(Request{Op: "status", Project: project})
	if _, err := conn.Write(append(body, '\n')); err != nil {
		return Status{}, err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return Status{}, err
	}
	var r response
	if err := json.Unmarshal(line, &r); err != nil {
		return Status{}, err
	}
	if r.Refusal != nil {
		return Status{}, r.Refusal
	}
	if r.Status == nil {
		return Status{}, errors.New("the service answered without a status")
	}
	return *r.Status, nil
}
