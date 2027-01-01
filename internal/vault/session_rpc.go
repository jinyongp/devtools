package vault

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/progress"
)

var ErrSessionProtocol = errors.New("key_session_protocol_mismatch")

type SessionEndpoint struct {
	Protocol  int    `json:"protocol"`
	VaultID   string `json:"vault_id"`
	SessionID string `json:"session_id"`
	Endpoint  string `json:"endpoint"`
}
type sessionHello struct {
	SessionEndpoint
	ControlProtocol int    `json:"control_protocol"`
	LockEpoch       uint64 `json:"lock_epoch"`
	Challenge       string `json:"challenge"`
}
type sessionRequest struct {
	LockEpoch   uint64        `json:"lock_epoch"`
	Protocol    int           `json:"protocol"`
	VaultID     string        `json:"vault_id"`
	SessionID   string        `json:"session_id"`
	Challenge   string        `json:"challenge"`
	Operation   string        `json:"operation"`
	Passphrase  []byte        `json:"passphrase,omitempty"`
	Interactive bool          `json:"interactive,omitempty"`
	Ticket      *LaunchTicket `json:"ticket,omitempty"`
}

// This is a private wire response. Never forward it into protocol diagnostics.
type sessionResponse struct {
	Status SessionStatus `json:"status"`
	Key    []byte        `json:"key,omitempty"`
	Error  string        `json:"error,omitempty"`
	Ticket *LaunchTicket `json:"ticket,omitempty"`
}

type sessionAdmissions struct {
	mu      sync.Mutex
	active  int
	changed chan struct{}
	pending atomic.Int32
}

func (a *sessionAdmissions) beginUse() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pending.Load() > 0 {
		return ErrLockPending
	}
	a.active++
	return nil
}
func (a *sessionAdmissions) finishUse() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.active--
	if a.changed != nil {
		close(a.changed)
		a.changed = nil
	}
}
func (a *sessionAdmissions) beginLock() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pending.Add(1)
}
func (a *sessionAdmissions) finishLock() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pending.Add(-1)
}
func (a *sessionAdmissions) drain(ctx context.Context) error {
	for {
		a.mu.Lock()
		if a.active == 0 {
			a.mu.Unlock()
			return nil
		}
		if a.changed == nil {
			a.changed = make(chan struct{})
		}
		changed := a.changed
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return ErrLockPending
		case <-changed:
		}
	}
}

func sessionCode(err error) string {
	if err == nil {
		return ""
	}
	for _, known := range KnownErrors() {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return ErrUnavailable.Error()
}
func sessionError(code string) error {
	if code == "" {
		return nil
	}
	for _, known := range KnownErrors() {
		if code == known.Error() {
			return known
		}
	}
	return ErrUnavailable
}
func ReadSessionEndpoint(directory string) (*SessionEndpoint, error) {
	r, err := platformfs.OpenRoot(directory, false)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer r.Close()
	b, err := r.ReadFile("session.json", MaxKeySlotBytes)
	if err != nil {
		return nil, ErrUnavailable
	}
	var e SessionEndpoint
	if StrictDecode(b, &e) != nil || !validID(e.VaultID) || !validID(e.SessionID) || e.Protocol < 1 || e.Endpoint != sessionEndpoint(directory, e.SessionID) {
		return nil, ErrRecovery
	}
	return &e, nil
}

// ServeKeySession is the private same-binary daemon entrypoint. It neither loads
// project commands nor starts application processes. A daemon lease prevents
// competing servers from replacing live endpoint metadata.
func ServeKeySession(ctx context.Context, directory string) error {
	r, err := platformfs.OpenRoot(directory, false)
	if err != nil {
		return ErrRecovery
	}
	defer r.Close()
	release, acquired, err := maintenance.TryLockExclusive(ctx, filepath.Join(directory, "session-daemon.lock"))
	if err != nil {
		return ErrRecovery
	}
	if !acquired {
		return ErrUnavailable
	}
	defer release()
	k, err := (KeyFileStore{Directory: directory}).Read()
	if err != nil {
		return err
	}
	id, err := NewID()
	if err != nil {
		return ErrUnavailable
	}
	endpoint := SessionEndpoint{Protocol: SessionProtocol, VaultID: k.VaultID, SessionID: id, Endpoint: sessionEndpoint(directory, id)}
	l, err := listenSession(directory, id)
	if err != nil {
		return err
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	b, err := json.Marshal(endpoint)
	if err != nil {
		return ErrInvalid
	}
	if err = r.WriteFile(ctx, "session.json", b, true); err != nil {
		return ErrRecovery
	}
	s := NewKeySession(directory)
	defer s.Close()
	admissions := &sessionAdmissions{}
	slots := make(chan struct{}, maxSessionConnections)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	for {
		c, err := l.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return ErrUnavailable
		}
		select {
		case slots <- struct{}{}:
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer func() { <-slots }()
				defer c.Close()
				serveSessionConnection(ctx, c, endpoint, s, admissions, cancel)
			}()
		default:
			c.Close()
		}
	}
}
func serveSessionConnection(ctx context.Context, c sessionConnection, endpoint SessionEndpoint, s *KeySession, admissions *sessionAdmissions, retire context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	if err := c.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return
	}
	challenge, err := NewID()
	if err != nil {
		return
	}
	if writeSessionFrame(c, sessionHello{SessionEndpoint: endpoint, ControlProtocol: 1, LockEpoch: s.lockEpoch(), Challenge: challenge}) != nil {
		return
	}
	var req sessionRequest
	defer func() { clear(req.Passphrase) }()
	if readSessionFrame(c, &req) != nil {
		return
	}
	if req.Protocol != endpoint.Protocol || req.VaultID != endpoint.VaultID || req.SessionID != endpoint.SessionID || subtle.ConstantTimeCompare([]byte(req.Challenge), []byte(challenge)) != 1 {
		writeSessionFrame(c, sessionResponse{Error: ErrSessionProtocol.Error()})
		return
	}
	// One-shot clients send no further input. EOF/extra input cancels native
	// work promptly instead of leaving an abandoned OS authentication prompt.
	watchDone := make(chan struct{})
	go func() { defer close(watchDone); waitSessionInput(ctx, c); cancel() }()
	defer func() { cancel(); c.Close(); <-watchDone }()
	var response sessionResponse
	if (req.Operation == "admit") != (req.Ticket != nil) {
		writeSessionFrame(c, sessionResponse{Status: s.Status(), Error: ErrInvalid.Error()})
		return
	}
	if req.Operation != "unlock" && (len(req.Passphrase) > 0 || req.Interactive) {
		writeSessionFrame(c, sessionResponse{Status: s.Status(), Error: ErrInvalid.Error()})
		return
	}
	// Count admitted deliveries, but never hold the state mutex while waiting
	// for native IPC or response writes. Lock drains that count outside mu.
	switch req.Operation {
	case "use", "inspect", "admit":
		err = admissions.beginUse()
		if err == nil {
			defer admissions.finishUse()
		}
	case "unlock":
		if admissions.pending.Load() > 0 {
			err = ErrLockPending
		}
	case "lock", "retire":
		admissions.beginLock()
		pendingLock := true
		defer func() {
			if pendingLock {
				admissions.finishLock()
			}
		}()
		if req.Operation == "lock" {
			// Persist manual intent before waiting for an already admitted
			// response. A daemon crash while draining must not lose the latch.
			err = s.Lock(ctx)
		} else {
			s.Close()
			err = DrainLaunches(ctx, s.directory)
		}
		if err == nil {
			err = admissions.drain(ctx)
		}
		// A successful lock response is a completion boundary. A following
		// explicit unlock must not observe this finished request as pending.
		if req.Operation == "lock" {
			admissions.finishLock()
			pendingLock = false
		}
	}
	if err != nil {
		writeSessionFrame(c, sessionResponse{Status: s.Status(), Error: sessionCode(err)})
		return
	}
	switch req.Operation {
	case "status":
	case "unlock":
		if len(req.Passphrase) > MaxPassphraseBytes {
			err = ErrTooLarge
			break
		}
		pass := NewMaterial(req.Passphrase)
		err = s.unlockAtEpoch(ctx, pass, req.Interactive, req.LockEpoch)
		pass.Destroy()
	case "inspect":
		var key *Material
		key, err = s.inspectCachedAtEpoch(ctx, &req.LockEpoch)
		if err == nil {
			response.Key = key.CopyBytes()
			key.Destroy()
			defer clear(response.Key)
		}
	case "use":
		var key *Material
		key, err = s.useAtEpoch(ctx, req.LockEpoch)
		if err == nil {
			response.Key = key.CopyBytes()
			response.Ticket = &LaunchTicket{VaultID: endpoint.VaultID, SessionID: endpoint.SessionID, Epoch: req.LockEpoch, ExpiresAt: time.Now().Add(30 * time.Second).UTC()}
			key.Destroy()
			defer clear(response.Key)
		}
	case "admit":
		err = s.authorizeLaunch(ctx, *req.Ticket, endpoint.SessionID)
	case "lock":
		// Intent and cache lock were committed before draining admissions.
	case "retire":
		// Volatile state was cleared before draining; manual intent survives.
	default:
		err = ErrInvalid
	}
	response.Status = s.Status()
	response.Error = sessionCode(err)
	if writeSessionFrame(c, response) == nil && req.Operation == "retire" && err == nil {
		retire()
	}
}

// SessionClient only connects to private, vault-bound endpoint metadata. Both
// endpoints verify OS users before the protocol exchanges any key material.
type SessionClient struct {
	Directory string
	Endpoint  SessionEndpoint
}

func OpenSessionClient(directory string) (*SessionClient, error) {
	e, err := ReadSessionEndpoint(directory)
	if err != nil {
		return nil, err
	}
	if e.Protocol != SessionProtocol {
		return nil, ErrSessionProtocol
	}
	k, err := (KeyFileStore{Directory: directory}).Read()
	if err != nil {
		return nil, err
	}
	if k.VaultID != e.VaultID {
		return nil, ErrRecovery
	}
	return &SessionClient{Directory: directory, Endpoint: *e}, nil
}
func (c *SessionClient) request(ctx context.Context, operation string, passphrase []byte, interactive bool) (*sessionResponse, error) {
	return c.requestWithTicket(ctx, operation, passphrase, interactive, nil)
}
func (c *SessionClient) requestWithTicket(ctx context.Context, operation string, passphrase []byte, interactive bool, ticket *LaunchTicket) (*sessionResponse, error) {
	if c.Endpoint.Protocol != SessionProtocol && operation != "retire" {
		return nil, ErrSessionProtocol
	}
	ctx, cancel := context.WithTimeout(ctx, sessionRequestTimeout)
	defer cancel()
	connection, err := dialSession(ctx, c.Endpoint.Endpoint)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	stop := context.AfterFunc(ctx, func() { connection.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err = connection.SetDeadline(deadline); err != nil {
		return nil, ErrUnavailable
	}
	var hello sessionHello
	if err = readSessionFrame(connection, &hello); err != nil {
		return nil, ErrUnavailable
	}
	if hello.SessionEndpoint != c.Endpoint || hello.ControlProtocol != 1 || !validID(hello.Challenge) {
		return nil, ErrSessionProtocol
	}
	req := sessionRequest{Protocol: c.Endpoint.Protocol, LockEpoch: hello.LockEpoch, VaultID: c.Endpoint.VaultID, SessionID: c.Endpoint.SessionID, Challenge: hello.Challenge, Operation: operation, Passphrase: passphrase, Interactive: interactive, Ticket: ticket}
	if err = writeSessionFrame(connection, req); err != nil {
		return nil, ErrUnavailable
	}
	var response sessionResponse
	if err = readSessionFrame(connection, &response); err != nil {
		clear(response.Key)
		return nil, ErrUnavailable
	}
	if response.Status.VaultID != c.Endpoint.VaultID {
		clear(response.Key)
		return nil, ErrIntegrity
	}
	if err = sessionError(response.Error); err != nil {
		clear(response.Key)
		return nil, MarkKeyStoreFailure(err, interactive)
	}
	if operation != "use" && operation != "inspect" && len(response.Key) > 0 {
		clear(response.Key)
		return nil, ErrIntegrity
	}
	return &response, nil
}
func (c *SessionClient) Status(ctx context.Context) (SessionStatus, error) {
	r, err := c.request(ctx, "status", nil, false)
	if err != nil {
		return SessionStatus{}, err
	}
	return r.Status, nil
}

// sessionRequestTimeout bounds one client request, which includes the wait for
// an OS prompt. It is not extended: the daemon and its native helper end their
// own work at the same bound, so a longer client wait would only outlive them.
// sessionTimeoutGrace is how long a client that gave up keeps asking whether the
// daemon finished unlocking just after the deadline.
var (
	sessionRequestTimeout = 30 * time.Second
	sessionTimeoutGrace   = 2 * time.Second
)

func (c *SessionClient) Unlock(ctx context.Context, passphrase *Material, interactive bool) error {
	message := "Unlocking the vault"
	if interactive {
		message = "Waiting for the OS authentication prompt; complete it in your desktop session"
	}
	defer progress.Begin(ctx, message)()
	b := passphrase.CopyBytes()
	defer clear(b)
	started := time.Now()
	_, err := c.request(ctx, "unlock", b, interactive)
	// Only the client's own deadline closing the connection is a wait that ran
	// out. An answer the daemon sent, even key_backend_unavailable near the
	// bound, is a key-store failure and keeps its meaning.
	_, answered := KeyStoreFailure(err)
	if err != nil && interactive && !answered && ctx.Err() == nil && errors.Is(err, ErrUnavailable) && time.Since(started) >= sessionRequestTimeout*9/10 {
		// The user may have approved at the last moment: the daemon finishes the
		// unlock on its own, so report success when it did.
		if c.unlockedWithin(ctx, sessionTimeoutGrace) {
			return nil
		}
		return MarkInteractionTimeout(err)
	}
	return err
}

func (c *SessionClient) unlockedWithin(ctx context.Context, grace time.Duration) bool {
	// The grace bounds the whole check, including a daemon that stops answering.
	ctx, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	deadline := time.Now().Add(grace)
	for {
		if status, err := c.Status(ctx); err == nil && status.State == Unlocked {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}
func (c *SessionClient) InspectCached(ctx context.Context) (*Material, error) {
	r, err := c.request(ctx, "inspect", nil, false)
	if err != nil {
		return nil, err
	}
	defer clear(r.Key)
	if len(r.Key) != 32 || r.Ticket != nil {
		return nil, ErrIntegrity
	}
	return NewMaterial(r.Key), nil
}
func (c *SessionClient) Use(ctx context.Context) (*Material, error) {
	key, _, err := c.UseWithTicket(ctx)
	return key, err
}
func (c *SessionClient) UseWithTicket(ctx context.Context) (*Material, *LaunchTicket, error) {
	r, err := c.request(ctx, "use", nil, false)
	if err != nil {
		return nil, nil, err
	}
	defer clear(r.Key)
	if len(r.Key) != 32 || r.Ticket == nil || !validLaunchTicket(*r.Ticket) || r.Ticket.SessionID != c.Endpoint.SessionID || r.Ticket.VaultID != c.Endpoint.VaultID {
		return nil, nil, ErrIntegrity
	}
	return NewMaterial(r.Key), r.Ticket, nil
}

// Renew gives a command more time to start with input that it has already, as
// one that waits for another computer. It fails when the vault was locked since.
func (c *SessionClient) Renew(ctx context.Context, ticket LaunchTicket) (LaunchTicket, error) {
	key, fresh, err := c.UseWithTicket(ctx)
	if err != nil {
		return ticket, err
	}
	key.Destroy()
	if fresh.VaultID != ticket.VaultID || fresh.SessionID != ticket.SessionID || fresh.Epoch != ticket.Epoch {
		return ticket, ErrLocked
	}
	ticket.ExpiresAt = fresh.ExpiresAt
	return ticket, nil
}
func (c *SessionClient) Lock(ctx context.Context) error {
	_, err := c.request(ctx, "lock", nil, false)
	return err
}
func (c *SessionClient) Retire(ctx context.Context) error {
	_, err := c.request(ctx, "retire", nil, false)
	return err
}
