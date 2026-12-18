package values

import (
	"path/filepath"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/vault"
)

// recoveryGuidance refines a failure once the store that observed it is known.
// The stored protection decides which authentication input to ask for.
type recoveryGuidance struct {
	message string // replaces the first message when set
	retry   string
	action  protocol.Action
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
	// starts a session or attempts native authentication.
	recovery func(root string) recoveryGuidance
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

func authenticationRecovery(root string) recoveryGuidance {
	g := recoveryGuidance{retry: "after_dependency_change"}
	slot, err := (vault.KeyFileStore{Directory: filepath.Join(root, "vault")}).Read()
	switch {
	case err != nil:
		g.action = protocol.LocalAction([]string{"devtools", "vault", "status"}, nil, "Inspect the same vault protection before choosing its authentication input.", "read")
	case slot.Backend == "passphrase":
		g.action = protocol.LocalAction([]string{"devtools", "vault", "unlock", "--passphrase-stdin"}, []string{"stdin"}, "Provide the vault passphrase through private stdin (or a private passphrase file), unlock this vault, then retry. Never put it in argv or chat.", "value_write")
	default:
		g.action = protocol.LocalAction([]string{"devtools", "vault", "unlock", "--interactive"}, nil, "Allow the OS authentication prompt to unlock this vault, then retry. Complete any prompt in your desktop session.", "value_write")
	}
	return g
}

func integrityRecovery(string) recoveryGuidance {
	return recoveryGuidance{
		message: "Cannot authenticate protected data. The passphrase may be incorrect or protected data may be damaged. Preserve the original keys and storage; do not delete or reinitialize them.",
		retry:   "inspect_first",
		action:  protocol.LocalAction([]string{"devtools", "vault", "status"}, nil, "Inspect the same vault state and verify the authentication input and original data before retrying.", "read"),
	}
}

var vaultGuidance = map[string]vaultGuidanceEntry{
	vault.ErrLocked.Error():              {message: "The vault is locked. Unlock its existing protection before retrying.", remedies: explicitUnlock, recovery: authenticationRecovery},
	vault.ErrKeyMissing.Error():          {message: "The vault key is missing. Inspect the existing protection and recover its original key.", remedies: inspectExistingProtection},
	vault.ErrIntegrity.Error():           {remedies: inspectExistingProtection, recovery: integrityRecovery},
	vault.ErrInvalid.Error():             {},
	vault.ErrTooLarge.Error():            {},
	vault.ErrUnavailable.Error():         {message: "The OS key store is unavailable in this session. Restore access to the existing key store before retrying.", remedies: inspectExistingProtection},
	vault.ErrRecovery.Error():            {remedies: inspectExistingProtection},
	vault.ErrLockPending.Error():         {},
	vault.ErrDenied.Error():              {message: "The OS key store denied or canceled access to this vault's key. Review its access permission and any authentication prompt before retrying.", remedies: inspectExistingProtection},
	vault.ErrInteractionRequired.Error(): {message: "The OS key store requires authentication UI. Run vault unlock --interactive in your desktop session, complete the prompt, then retry.", remedies: explicitUnlock, recovery: authenticationRecovery},
	vault.ErrBackendLocked.Error():       {message: "The OS key store is locked. Unlock it in your desktop session, then unlock this vault.", remedies: explicitUnlock, recovery: authenticationRecovery},
	vault.ErrSessionProtocol.Error():     {},
	vault.ErrInputChanged.Error():        {},
}
