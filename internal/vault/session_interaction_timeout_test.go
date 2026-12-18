package vault

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// delayedPromptProtector models an OS prompt answered after a delay. A patient
// prompt honors cancellation like the native helper that is killed with it.
type delayedPromptProtector struct {
	Protector
	delay   time.Duration
	patient bool
	fail    error // returned after the delay instead of the key
}

func (p delayedPromptProtector) Unwrap(ctx context.Context, b []byte) ([]byte, error) {
	if p.fail != nil {
		time.Sleep(p.delay)
		return nil, p.fail
	}
	if p.patient {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else {
		time.Sleep(p.delay)
	}
	return p.Protector.Unwrap(context.Background(), b)
}

// fixtureFailure makes the next fixture's native unlock fail with this error.
var fixtureFailure error

// interactionFixture serves one real session socket whose native unlock needs
// the given time, and returns a client that waits only for the given timeout.
func interactionFixture(t *testing.T, promptDelay, clientTimeout time.Duration, patient bool) *SessionClient {
	c, _ := interactionFixtureWithSession(t, promptDelay, clientTimeout, patient)
	return c
}

func interactionFixtureWithSession(t *testing.T, promptDelay, clientTimeout time.Duration, patient bool) (*SessionClient, *KeySession) {
	t.Helper()
	failure := fixtureFailure
	oldTimeout, oldGrace := sessionRequestTimeout, sessionTimeoutGrace
	sessionRequestTimeout, sessionTimeoutGrace = clientTimeout, time.Second
	t.Cleanup(func() { sessionRequestTimeout, sessionTimeoutGrace = oldTimeout, oldGrace })
	id, _ := NewID()
	wrapping := NewMaterial(bytes.Repeat([]byte{0x5a}, 32))
	t.Cleanup(wrapping.Destroy)
	p := sessionTestProtector{id: id, key: wrapping}
	dir := filepath.Join(privateTempDir(t), "vault")
	key, err := (KeyFileStore{Directory: dir}).Initialize(context.Background(), id, "dpapi", p)
	if err != nil {
		t.Fatal(err)
	}
	key.Destroy()
	s := NewKeySession(dir)
	t.Cleanup(func() { s.Close() })
	s.protector = func(KeyFile, *Material, bool) (Protector, error) {
		return delayedPromptProtector{p, promptDelay, patient, failure}, nil
	}
	sessionID, _ := NewID()
	endpoint := SessionEndpoint{Protocol: SessionProtocol, VaultID: id, SessionID: sessionID, Endpoint: sessionEndpoint(dir, sessionID)}
	l, err := listenSession(dir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); l.Close() })
	admissions := &sessionAdmissions{}
	go func() {
		for {
			c, err := l.Accept(ctx)
			if err != nil {
				return
			}
			go func() { defer c.Close(); serveSessionConnection(ctx, c, endpoint, s, admissions, func() {}) }()
		}
	}()
	return &SessionClient{Directory: dir, Endpoint: endpoint}, s
}

// A prompt that is never completed ends the wait at the bound with a distinct
// cause, while the public code stays key_backend_unavailable.
func TestInteractiveUnlockWaitEndsAsInteractionTimeout(t *testing.T) {
	c := interactionFixture(t, time.Hour, 500*time.Millisecond, true)
	started := time.Now()
	err := c.Unlock(context.Background(), nil, true)
	if !InteractionTimedOut(err) || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected an interaction timeout, got %v", err)
	}
	if waited := time.Since(started); waited > 5*time.Second {
		t.Fatalf("wait was not bounded: %v", waited)
	}
	if status, _ := c.Status(context.Background()); status.State == Unlocked {
		t.Fatal("a timed-out prompt unlocked the vault")
	}
}

// Only a request that allowed the prompt can time out waiting for it.
func TestNonInteractiveUnlockFailureIsNotAnInteractionTimeout(t *testing.T) {
	c := interactionFixture(t, time.Hour, 300*time.Millisecond, true)
	if err := c.Unlock(context.Background(), nil, false); err == nil || InteractionTimedOut(err) {
		t.Fatalf("non-interactive unlock was classified as a prompt timeout: %v", err)
	}
}

// A key store that answers with unavailable is not a prompt that ran out, quickly
// or just before the bound: only the client giving up on a silent daemon is.
func TestInteractiveUnavailableAnswerIsNotAnInteractionTimeout(t *testing.T) {
	for _, delay := range []time.Duration{0, 450 * time.Millisecond} {
		fixtureFailure = ErrUnavailable
		c := interactionFixture(t, delay, 500*time.Millisecond, false)
		fixtureFailure = nil
		err := c.Unlock(context.Background(), nil, true)
		if !errors.Is(err, ErrUnavailable) || InteractionTimedOut(err) {
			t.Fatalf("delay %v: an answered unavailable was classified as %v", delay, err)
		}
	}
}

// A silent daemon is cut off at the client's bound, not after a second 30-second
// wait for the follow-up status check.
func TestInteractionTimeoutFollowUpIsBounded(t *testing.T) {
	c := interactionFixture(t, time.Hour, 400*time.Millisecond, true)
	started := time.Now()
	if err := c.Unlock(context.Background(), nil, true); !InteractionTimedOut(err) {
		t.Fatal(err)
	}
	if waited := time.Since(started); waited > 400*time.Millisecond+sessionTimeoutGrace+time.Second {
		t.Fatalf("follow-up outlived the grace: %v", waited)
	}
}

// Reproduced race at the bound: approval that lands after the client stopped
// waiting is NOT accepted, because the daemon cancels native work when the
// client disconnects. The result is a timeout with retry guidance and a vault
// that stays locked, never an unlocked vault the user was told had failed.
func TestInteractiveUnlockApprovedAfterTheClientGaveUpStaysLocked(t *testing.T) {
	c := interactionFixture(t, 650*time.Millisecond, 500*time.Millisecond, false)
	if err := c.Unlock(context.Background(), nil, true); !InteractionTimedOut(err) {
		t.Fatalf("late approval was reported as %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if status, _ := c.Status(context.Background()); status.State == Unlocked {
		t.Fatalf("late approval unlocked the vault after reporting failure")
	}
}

// When the daemon did finish unlocking right at the deadline, asking it again
// reports that instead of a spurious timeout.
func TestUnlockedWithinSeesAnUnlockThatFinishedAtTheDeadline(t *testing.T) {
	c, s := interactionFixtureWithSession(t, 0, time.Second, true)
	if c.unlockedWithin(context.Background(), 200*time.Millisecond) {
		t.Fatal("a locked vault was reported unlocked")
	}
	if err := s.Unlock(context.Background(), nil, true); err != nil {
		t.Fatal(err)
	}
	if !c.unlockedWithin(context.Background(), 200*time.Millisecond) {
		t.Fatal("an unlocked vault was reported locked")
	}
}
