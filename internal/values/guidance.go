package values

import (
	"errors"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/vault"
)

// recoveryGuidance refines a failure once the store that observed it is known.
// The stored protection decides which authentication input to ask for.
type recoveryGuidance struct {
	message string // replaces the first message when set
	reason  string // replaces details.reason when set
	retry   string
	action  protocol.Action
}

const (
	reasonApprovalRequired = "os_approval_required"
	reasonPromptNotDone    = "os_prompt_not_completed"
	reasonAccessDenied     = "os_access_denied"
	reasonUnknown          = "unknown"

	reasonInteractionTimeout  = "interaction_timeout"
	interactionTimeoutMessage = "The OS authentication prompt was not completed in time. Run vault unlock --interactive again while you can complete the prompt in your desktop session."
)

func interactionTimeoutRemedy() protocol.Remedy {
	return protocol.Remedy{Relation: protocol.SameStoreAction, Effect: "value_write", Argv: []string{"devtools", "vault", "unlock", "--interactive"}, RequiredInputs: []string{}, Message: "Run the unlock again and complete the OS authentication prompt in your desktop session."}
}

// denialReason classifies a key-store denial from what the client knows: only
// failures that came back from a key-store request count, so a sentinel reused
// by a serialization guard is never presented as an OS approval.
//
// Allowing the prompt resolves a macOS Keychain refusal. Linux reports a missing
// prompt permission as key_interaction_required, so a request that did not allow
// the prompt was refused by a peer or D-Bus check that a prompt cannot change;
// when it did allow the prompt, a dismissed prompt is also reported as a denial.
// Windows DPAPI never shows a prompt.
func denialReason(err error) string {
	interactive, fromKeyStore := vault.KeyStoreFailure(err)
	switch {
	case !fromKeyStore:
		return reasonUnknown
	case vault.NativeBackend() == "dpapi" || vault.NativeBackend() == "secret-service" && !interactive:
		return reasonAccessDenied
	case interactive:
		return reasonPromptNotDone
	default:
		return reasonApprovalRequired
	}
}

// deniedRecovery chooses the next step for a key-store denial by the reason
// and the stored protection. Only the macOS Keychain offers a prompt that
// --interactive can allow.
func deniedRecovery(root, reason string, _ bool) recoveryGuidance {
	g := recoveryGuidance{retry: "after_dependency_change", reason: reason}
	slot, err := (vault.KeyFileStore{Directory: filepath.Join(root, "vault")}).Read()
	switch {
	case err != nil || reason == reasonUnknown || reason == "":
		g.action = protocol.LocalAction([]string{"devtools", "vault", "status"}, nil, "Inspect the same vault protection before choosing its authentication input.", "read")
	case slot.Backend == "passphrase":
		g.action = protocol.LocalAction([]string{"devtools", "vault", "unlock", "--passphrase-stdin"}, []string{"stdin"}, "Provide the vault passphrase through private stdin (or a private passphrase file), unlock this vault, then retry. Never put it in argv or chat.", "value_write")
	case reason == reasonAccessDenied:
		g.message = "The OS key store refused access to this vault's key, and allowing a prompt would not change that. Run devtools as the same user and desktop session that created the vault, not through sudo or another account, then inspect its protection."
		g.action = protocol.LocalAction([]string{"devtools", "vault", "status"}, nil, "Inspect the same vault protection before choosing its authentication input.", "read")
	case reason == reasonPromptNotDone:
		g.message = "The OS authentication prompt was declined or did not complete. Run the same unlock again and complete the prompt in your desktop session."
		g.action = protocol.LocalAction([]string{"devtools", "vault", "unlock", "--interactive"}, nil, "Run the unlock again and complete the OS authentication prompt in your desktop session.", "value_write")
	default:
		g.message = "The OS key store needs your approval before this command can read the vault key. Run vault unlock --interactive in your desktop session, approve the prompt, then retry."
		g.action = protocol.LocalAction([]string{"devtools", "vault", "unlock", "--interactive"}, nil, "Allow the OS authentication prompt to unlock this vault, then retry. Complete any prompt in your desktop session.", "value_write")
	}
	return g
}

// vaultGuidanceEntry is the one place that decides what a vault failure tells
// the user. Every vault.KnownErrors code has an entry, even when it keeps the
// generic message and offers no remedy, so a new failure cannot ship unnoticed.
type vaultGuidanceEntry struct {
	// message explains the failure; empty keeps the generic message.
	message string
	// remedies is the first remedy, chosen without knowing the store.
	remedies func() []protocol.Remedy
	// recovery replaces it once the store is known. Reading the key slot never
	// starts a session or attempts native authentication. Without an action,
	// the first guidance stays. An isolated root has no native key store.
	recovery func(root, reason string, isolated bool) recoveryGuidance
}

const genericVaultMessage = "Cannot prepare verified profile values."

// HasVaultRecovery reports whether Recover refines this vault failure with the
// observing store. Callers that must not annotate unrelated domains use it to
// share only vault recovery.
func HasVaultRecovery(code string) bool {
	entry, known := vaultGuidance[code]
	return known && entry.recovery != nil
}

func inspectExistingProtection() []protocol.Remedy {
	return []protocol.Remedy{{Relation: protocol.SameStoreAction, Argv: []string{"devtools", "vault", "status"}, RequiredInputs: []string{}, Message: "Inspect existing protection. Initialize only an uninitialized vault; recover existing keys and storage when recovery is required."}}
}

func explicitUnlock() []protocol.Remedy {
	return []protocol.Remedy{{Relation: protocol.SameStoreAction, Effect: "value_write", Argv: []string{"devtools", "vault", "unlock"}, RequiredInputs: []string{}, Message: "Explicitly unlock the existing vault. For passphrase protection, use --passphrase-file or --passphrase-stdin in non-interactive use."}}
}

func authenticationRecovery(root, _ string, _ bool) recoveryGuidance {
	g := recoveryGuidance{retry: "after_dependency_change"}
	slot, err := (vault.KeyFileStore{Directory: filepath.Join(root, "vault")}).Read()
	switch {
	case err != nil:
		g.action = protocol.LocalAction([]string{"devtools", "vault", "status"}, nil, "Inspect the same vault protection before choosing its authentication input.", "read")
	case slot.Backend == "passphrase":
		g.action = protocol.LocalAction([]string{"devtools", "vault", "unlock", "--passphrase-stdin"}, []string{"stdin"}, "Provide the vault passphrase through private stdin (or a private passphrase file), unlock this vault, then retry. Never put it in argv or chat.", "value_write")
	default:
		// DPAPI shows no prompt, so --interactive is accepted and has no effect
		// there; the installed Windows scenario runs this exact command.
		g.action = protocol.LocalAction([]string{"devtools", "vault", "unlock", "--interactive"}, nil, "Allow the OS authentication prompt to unlock this vault, then retry. Complete any prompt in your desktop session.", "value_write")
	}
	return g
}

func integrityRecovery(string, string, bool) recoveryGuidance {
	return recoveryGuidance{
		message: "Cannot authenticate protected data. The passphrase may be incorrect or protected data may be damaged. Preserve the original keys and storage; do not delete or reinitialize them.",
		retry:   "inspect_first",
		action:  protocol.LocalAction([]string{"devtools", "vault", "status"}, nil, "Inspect the same vault state and verify the authentication input and original data before retrying.", "read"),
	}
}

// missingKeyRecovery asks for the first setup of a vault that never existed.
// Otherwise the first guidance stays, because a lost key has no single remedy.
func missingKeyRecovery(root, _ string, isolated bool) recoveryGuidance {
	_, err := (vault.KeyFileStore{Directory: filepath.Join(root, "vault")}).Read()
	if !errors.Is(err, vault.ErrKeyMissing) || missingKey(root) != nil {
		return recoveryGuidance{}
	}
	argv, next := []string{"devtools", "vault", "init"}, "Set up the vault once, then run this command again."
	if isolated {
		argv = append(argv, "--backend", "passphrase")
		next = "Set up the vault once with a passphrase, then run this command again. Without a terminal, add --passphrase-stdin or --passphrase-file."
	}
	return recoveryGuidance{
		message: "The vault is not set up yet.",
		reason:  "vault_uninitialized",
		retry:   "after_dependency_change",
		action:  protocol.LocalAction(argv, nil, next, "value_write"),
	}
}

var vaultGuidance = map[string]vaultGuidanceEntry{
	vault.ErrLocked.Error():              {message: "The vault is locked. Unlock its existing protection before retrying.", remedies: explicitUnlock, recovery: authenticationRecovery},
	vault.ErrKeyMissing.Error():          {message: "The vault key is missing. Inspect the existing protection and recover its original key.", remedies: inspectExistingProtection, recovery: missingKeyRecovery},
	vault.ErrIntegrity.Error():           {remedies: inspectExistingProtection, recovery: integrityRecovery},
	vault.ErrInvalid.Error():             {},
	vault.ErrTooLarge.Error():            {},
	vault.ErrUnavailable.Error():         {message: "The OS key store is unavailable in this session. Restore access to the existing key store before retrying.", remedies: inspectExistingProtection},
	vault.ErrRecovery.Error():            {remedies: inspectExistingProtection},
	vault.ErrLockPending.Error():         {},
	vault.ErrDenied.Error():              {message: "The OS key store denied or canceled access to this vault's key. Review its access permission and any authentication prompt before retrying.", remedies: inspectExistingProtection, recovery: deniedRecovery},
	vault.ErrInteractionRequired.Error(): {message: "The OS key store requires authentication UI. Run vault unlock --interactive in your desktop session, complete the prompt, then retry.", remedies: explicitUnlock, recovery: authenticationRecovery},
	vault.ErrBackendLocked.Error():       {message: "The OS key store is locked. Unlock it in your desktop session, then unlock this vault.", remedies: explicitUnlock, recovery: authenticationRecovery},
	vault.ErrSessionProtocol.Error():     {},
	vault.ErrInputChanged.Error():        {},
}
