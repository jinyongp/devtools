package vault

import "errors"

// keyStoreFailure records that a failure came from asking the OS key store (or
// the session that talks to it) and whether that request allowed OS prompts.
// The wire carries only the closed error code, so this client-side context is
// what separates "approval is needed" from "someone declined the prompt".
// The wrapped error keeps its identity and text for errors.Is and diagnostics.
type keyStoreFailure struct {
	err         error
	interactive bool
}

func (f keyStoreFailure) Error() string { return f.err.Error() }
func (f keyStoreFailure) Unwrap() error { return f.err }

// MarkKeyStoreFailure tags an error returned by a key-store request.
func MarkKeyStoreFailure(err error, interactive bool) error {
	if err == nil {
		return nil
	}
	return keyStoreFailure{err: err, interactive: interactive}
}

// interactionTimeout marks an explicitly interactive request whose wait for the
// OS authentication prompt ran out. It keeps the public key_backend_unavailable
// identity; only its cause differs from a key store that is not there.
type interactionTimeout struct{ cause error }

func (e interactionTimeout) Error() string   { return ErrUnavailable.Error() }
func (e interactionTimeout) Unwrap() []error { return []error{ErrUnavailable, e.cause} }

// MarkInteractionTimeout tags a failure that is the end of the wait for a prompt
// the user was asked to complete.
func MarkInteractionTimeout(cause error) error { return interactionTimeout{cause: cause} }

// InteractionTimedOut reports whether err ended a wait for an OS prompt.
func InteractionTimedOut(err error) bool {
	var t interactionTimeout
	return errors.As(err, &t)
}

// KeyStoreFailure reports whether err came from a key-store request, and if so
// whether that request allowed OS prompts. Errors that merely share a sentinel,
// such as the serialization guards of private payloads, are not key-store
// failures.
func KeyStoreFailure(err error) (interactive, fromKeyStore bool) {
	var f keyStoreFailure
	if errors.As(err, &f) {
		return f.interactive, true
	}
	return false, false
}
