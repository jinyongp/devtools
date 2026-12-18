package values

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/vault"
)

// These tests pin what each vault failure tells the user today, per stored
// protection, so message and remedy sources can be consolidated without a
// behavior change. Later units change rows deliberately and justify each change
// against the expected-guidance table in the workstream spec.

// pinnedRemedy compares every field a caller can observe, including how
// absent required inputs are represented and the relation used for binding.
type pinnedRemedy struct {
	relation                      protocol.ActionRelation
	effect, argv, inputs, message string
}

const (
	noInputs    = "[]string(nil)"
	emptyInputs = "[]string{}"
)

var (
	remedyNone      = pinnedRemedy{}
	remedyStatusOwn = pinnedRemedy{protocol.SameStoreAction, "read", "devtools vault status", emptyInputs, "Inspect the same vault protection before choosing its authentication input."}
	remedyStatusKey = pinnedRemedy{protocol.SameStoreAction, "", "devtools vault status", emptyInputs, "Inspect existing protection. Initialize only an uninitialized vault; recover existing keys and storage when recovery is required."}
	remedyIntegrity = pinnedRemedy{protocol.SameStoreAction, "read", "devtools vault status", emptyInputs, "Inspect the same vault state and verify the authentication input and original data before retrying."}
	remedyPassStdin = pinnedRemedy{protocol.SameStoreAction, "value_write", "devtools vault unlock --passphrase-stdin", `[]string{"stdin"}`, "Provide the vault passphrase through private stdin (or a private passphrase file), unlock this vault, then retry. Never put it in argv or chat."}
	remedyInteract  = pinnedRemedy{protocol.SameStoreAction, "value_write", "devtools vault unlock --interactive", emptyInputs, "Allow the OS authentication prompt to unlock this vault, then retry. Complete any prompt in your desktop session."}
	remedyPlainOpen = pinnedRemedy{protocol.SameStoreAction, "value_write", "devtools vault unlock", emptyInputs, "Explicitly unlock the existing vault. For passphrase protection, use --passphrase-file or --passphrase-stdin in non-interactive use."}
)

const genericPrepareMessage = "Cannot prepare verified profile values."

// vaultGuidanceRows lists every failure the value paths can report. The columns
// are the expected remedy with no key slot, a passphrase slot and a native slot,
// followed by the retry hint that Recover attaches.
var vaultGuidanceRows = []struct {
	cause                 error
	message               string
	none, passphrase, nat pinnedRemedy
	retry                 string
	remedyWithoutRecover  pinnedRemedy
}{
	{vault.ErrLocked, "The vault is locked. Unlock its existing protection before retrying.", remedyStatusOwn, remedyPassStdin, remedyInteract, "after_dependency_change", remedyPlainOpen},
	{vault.ErrKeyMissing, "The vault key is missing. Inspect the existing protection and recover its original key.", remedyStatusKey, remedyStatusKey, remedyStatusKey, "", remedyStatusKey},
	{vault.ErrIntegrity, "Cannot authenticate protected data. The passphrase may be incorrect or protected data may be damaged. Preserve the original keys and storage; do not delete or reinitialize them.", remedyIntegrity, remedyIntegrity, remedyIntegrity, "inspect_first", remedyStatusKey},
	{vault.ErrInvalid, genericPrepareMessage, remedyNone, remedyNone, remedyNone, "", remedyNone},
	{vault.ErrTooLarge, genericPrepareMessage, remedyNone, remedyNone, remedyNone, "", remedyNone},
	{vault.ErrUnavailable, "The OS key store is unavailable in this session. Restore access to the existing key store before retrying.", remedyStatusKey, remedyStatusKey, remedyStatusKey, "", remedyStatusKey},
	{vault.ErrRecovery, genericPrepareMessage, remedyStatusKey, remedyStatusKey, remedyStatusKey, "", remedyStatusKey},
	{vault.ErrLockPending, genericPrepareMessage, remedyNone, remedyNone, remedyNone, "", remedyNone},
	{vault.ErrDenied, "The OS key store denied or canceled access to this vault's key. Review its access permission and any authentication prompt before retrying.", remedyStatusKey, remedyStatusKey, remedyStatusKey, "", remedyStatusKey},
	{vault.ErrInteractionRequired, "The OS key store requires authentication UI. Run vault unlock --interactive in your desktop session, complete the prompt, then retry.", remedyStatusOwn, remedyPassStdin, remedyInteract, "after_dependency_change", remedyPlainOpen},
	{vault.ErrBackendLocked, "The OS key store is locked. Unlock it in your desktop session, then unlock this vault.", remedyStatusOwn, remedyPassStdin, remedyInteract, "after_dependency_change", remedyPlainOpen},
	{vault.ErrSessionProtocol, genericPrepareMessage, remedyNone, remedyNone, remedyNone, "", remedyNone},
	{vault.ErrInputChanged, genericPrepareMessage, remedyNone, remedyNone, remedyNone, "", remedyNone},
}

func pinnedRemedyOf(t *testing.T, e *protocol.Error) pinnedRemedy {
	t.Helper()
	raw, present := e.Details["remedies"]
	if !present {
		return remedyNone
	}
	remedies, ok := raw.([]protocol.Remedy)
	if !ok || len(remedies) != 1 {
		t.Fatalf("%s: unexpected remedies %v", e.Code, raw)
	}
	r := remedies[0]
	if r.State != "" || len(r.Bindings) != 0 || len(r.Inputs) != 0 || len(r.InputSteps) != 0 {
		t.Fatalf("%s: remedy carries unexpected binding state %+v", e.Code, r)
	}
	return pinnedRemedy{r.Relation, r.Effect, strings.Join(r.Argv, " "), fmt.Sprintf("%#v", r.RequiredInputs), r.Message}
}

func writeKeySlot(t *testing.T, root, backend string) {
	t.Helper()
	dir := filepath.Join(root, "vault")
	prepared, err := platformfs.OpenRoot(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = prepared.Close(); err != nil {
		t.Fatal(err)
	}
	id, err := vault.NewID()
	if err != nil {
		t.Fatal(err)
	}
	// Routing metadata is enough to choose guidance; no key store is read.
	raw, _ := json.Marshal(vault.KeyFile{Format: vault.StorageVersion, VaultID: id, Backend: backend, Wrapped: []byte{1}})
	if err = maintenance.Write(filepath.Join(dir, "key-slot.json"), raw); err != nil {
		t.Fatal(err)
	}
}

func TestVaultFailureGuidanceIsPinned(t *testing.T) {
	slots := []struct {
		name, backend string
		pick          func(i int) pinnedRemedy
	}{
		{"no-slot", "", func(i int) pinnedRemedy { return vaultGuidanceRows[i].none }},
		{"passphrase", "passphrase", func(i int) pinnedRemedy { return vaultGuidanceRows[i].passphrase }},
		{"keychain", "keychain", func(i int) pinnedRemedy { return vaultGuidanceRows[i].nat }},
		{"secret-service", "secret-service", func(i int) pinnedRemedy { return vaultGuidanceRows[i].nat }},
	}
	for _, slot := range slots {
		root := t.TempDir()
		if slot.backend != "" {
			writeKeySlot(t, root, slot.backend)
		}
		for i, row := range vaultGuidanceRows {
			e := VaultError(context.Background(), row.cause)
			Recover(e, root, "example", "", "", protocol.InvocationContext{})
			name := slot.name + "/" + row.cause.Error()
			if e.Code != row.cause.Error() || e.ExitCode != 3 || e.Message != row.message {
				t.Errorf("%s: code=%q exit=%d message=%q", name, e.Code, e.ExitCode, e.Message)
			}
			if got := pinnedRemedyOf(t, e); got != slot.pick(i) {
				t.Errorf("%s: remedy %+v, want %+v", name, got, slot.pick(i))
			}
			retry, _ := e.Details["retry"].(string)
			if retry != row.retry {
				t.Errorf("%s: retry %q, want %q", name, retry, row.retry)
			}
		}
	}
}

// A failure added to vault.KnownErrors must be decided here and in the guidance
// table, even when the decision is to keep the generic message and no remedy.
func TestEveryKnownVaultFailureHasGuidance(t *testing.T) {
	known := vault.KnownErrors()
	if len(known) != len(vaultGuidanceRows) || len(known) != len(vaultGuidance) {
		t.Fatalf("known failures %d, pinned rows %d, guidance entries %d", len(known), len(vaultGuidanceRows), len(vaultGuidance))
	}
	for i, cause := range known {
		if vaultGuidanceRows[i].cause != cause {
			t.Errorf("pinned row %d is %v, want %v", i, vaultGuidanceRows[i].cause, cause)
		}
		if _, ok := vaultGuidance[cause.Error()]; !ok {
			t.Errorf("%v has no guidance entry", cause)
		}
	}
	for _, code := range []string{"vault_locked", "key_interaction_required", "key_backend_locked", "integrity_failed"} {
		if !HasVaultRecovery(code) {
			t.Errorf("%s lost its store-aware recovery", code)
		}
	}
	if HasVaultRecovery("key_access_denied") || HasVaultRecovery("storage_error") {
		t.Error("recovery gained codes without a decision")
	}
	// A failure outside the vault domain keeps only the store context.
	e := protocol.NewError("storage_error", "x", 3, nil)
	Recover(e, t.TempDir(), "example", "", "", protocol.InvocationContext{})
	if _, present := e.Details["remedies"]; present || e.Details["retry"] != nil || e.Message != "x" {
		t.Errorf("storage_error was annotated: %v", e.Details)
	}
}

// Callers that do not run Recover keep the first remedy VaultError chose.
func TestVaultFailureGuidanceWithoutRecoverIsPinned(t *testing.T) {
	for _, row := range vaultGuidanceRows {
		e := VaultError(context.Background(), row.cause)
		if got := pinnedRemedyOf(t, e); got != row.remedyWithoutRecover {
			t.Errorf("%s: remedy %+v, want %+v", row.cause, got, row.remedyWithoutRecover)
		}
		// Only Recover supplies the longer integrity message.
		want := row.message
		if row.cause == vault.ErrIntegrity {
			want = genericPrepareMessage
		}
		if e.Message != want || e.ExitCode != 3 || e.Details["retry"] != nil {
			t.Errorf("%s: message %q exit %d details %v", row.cause, e.Message, e.ExitCode, e.Details)
		}
	}
}
