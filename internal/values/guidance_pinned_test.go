package values

import (
	"context"
	"encoding/json"
	"errors"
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
	remedyInit      = pinnedRemedy{protocol.SameStoreAction, "value_write", "devtools vault init", emptyInputs, "Set up the vault once, then run this command again."}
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
	{vault.ErrKeyMissing, "The vault key is missing. Inspect the existing protection and recover its original key.", remedyInit, remedyStatusKey, remedyStatusKey, "", remedyStatusKey},
	{vault.ErrIntegrity, "Cannot authenticate protected data. The passphrase may be incorrect or protected data may be damaged. Preserve the original keys and storage; do not delete or reinitialize them.", remedyIntegrity, remedyIntegrity, remedyIntegrity, "inspect_first", remedyStatusKey},
	{vault.ErrInvalid, genericPrepareMessage, remedyNone, remedyNone, remedyNone, "", remedyNone},
	{vault.ErrTooLarge, genericPrepareMessage, remedyNone, remedyNone, remedyNone, "", remedyNone},
	{vault.ErrUnavailable, "The OS key store is unavailable in this session. Restore access to the existing key store before retrying.", remedyStatusKey, remedyStatusKey, remedyStatusKey, "", remedyStatusKey},
	{vault.ErrRecovery, genericPrepareMessage, remedyStatusKey, remedyStatusKey, remedyStatusKey, "", remedyStatusKey},
	{vault.ErrLockPending, genericPrepareMessage, remedyNone, remedyNone, remedyNone, "", remedyNone},
	{vault.ErrDenied, "The OS key store denied or canceled access to this vault's key. Review its access permission and any authentication prompt before retrying.", remedyStatusOwn, remedyStatusOwn, remedyStatusOwn, "after_dependency_change", remedyStatusKey},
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
		root := privateTempDir(t)
		if slot.backend != "" {
			writeKeySlot(t, root, slot.backend)
		}
		for i, row := range vaultGuidanceRows {
			e := VaultError(context.Background(), row.cause)
			Recover(e, root, "example", "", "", protocol.InvocationContext{})
			name := slot.name + "/" + row.cause.Error()
			if slot.backend == "" && row.cause == vault.ErrKeyMissing {
				// Without a slot and protected data there never was a vault.
				row.message, row.retry = "The vault is not set up yet.", "after_dependency_change"
			}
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

// A slot that disappeared must never lead to a new vault over protected data.
func TestLostKeyIsNotAnUnusedVault(t *testing.T) {
	root := privateTempDir(t)
	dir, err := platformfs.OpenRoot(filepath.Join(root, "profiles"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err = dir.Close(); err != nil {
		t.Fatal(err)
	}
	if err = maintenance.Write(filepath.Join(root, "profiles", "vault-catalog.json"), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	e := VaultError(context.Background(), vault.ErrKeyMissing)
	Recover(e, root, "example", "", "", protocol.InvocationContext{})
	if got := pinnedRemedyOf(t, e); got != remedyStatusKey || e.Details["reason"] != nil {
		t.Errorf("remedy %+v, details %v", got, e.Details)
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
	if !HasVaultRecovery("key_access_denied") {
		t.Error("a key-store denial must be refined by the stored protection")
	}
	if HasVaultRecovery("storage_error") {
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

// A wait for the OS prompt that ran out keeps the public code and tells the user
// to run the same explicit command again; an unmarked unavailable key store does
// not claim a prompt was involved.
func TestInteractionTimeoutGuidance(t *testing.T) {
	timed := VaultError(context.Background(), vault.MarkKeyStoreFailure(vault.MarkInteractionTimeout(vault.ErrUnavailable), true))
	body, err := json.Marshal(protocol.Public(timed, "vault unlock"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details struct {
			Reason   string `json:"reason"`
			Retry    string `json:"retry"`
			Remedies []struct {
				Argv []string `json:"argv"`
			} `json:"remedies"`
		} `json:"details"`
	}
	if err = json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Code != "key_backend_unavailable" || decoded.Details.Reason != "interaction_timeout" || decoded.Details.Retry != "after_dependency_change" ||
		len(decoded.Details.Remedies) != 1 || strings.Join(decoded.Details.Remedies[0].Argv, " ") != "devtools vault unlock --interactive" ||
		!strings.Contains(decoded.Message, "not completed in time") {
		t.Fatalf("%s", body)
	}
	plain := VaultError(context.Background(), vault.ErrUnavailable)
	if plain.Details["reason"] != nil || strings.Contains(plain.Message, "prompt") {
		t.Fatalf("an unavailable key store claimed a prompt timeout: %v %s", plain.Details, plain.Message)
	}
}

// A key-store denial is explained by where it came from: whether the request
// allowed OS prompts and which protection the vault uses. Each row is derived
// from the expected-guidance table in the workstream spec, not from the output.
func TestKeyStoreDenialGuidanceByCause(t *testing.T) {
	const (
		approvalMessage = "The OS key store needs your approval before this command can read the vault key. Run vault unlock --interactive in your desktop session, approve the prompt, then retry."
		promptMessage   = "The OS authentication prompt was declined or did not complete. Run the same unlock again and complete the prompt in your desktop session."
		windowsMessage  = "The OS key store refused access to this vault's key, and allowing a prompt would not change that. Run devtools as the same user and desktop session that created the vault, not through sudo or another account, then inspect its protection."
	)
	onKeychain := vault.NativeBackend() == "keychain"
	rows := []struct {
		name, backend string
		marked        bool
		interactive   bool
		reason        string
		message       string
		argv          string
	}{
		{"keychain/ordinary", "keychain", true, false, "os_approval_required", approvalMessage, "devtools vault unlock --interactive"},
		{"secret-service/ordinary", "secret-service", true, false, "os_approval_required", approvalMessage, "devtools vault unlock --interactive"},
		{"keychain/prompt-declined", "keychain", true, true, "os_prompt_not_completed", promptMessage, "devtools vault unlock --interactive"},
		{"secret-service/prompt-dismissed", "secret-service", true, true, "os_prompt_not_completed", promptMessage, "devtools vault unlock --interactive"},
		{"dpapi/denied", "dpapi", true, false, "os_access_denied", windowsMessage, "devtools vault status"},
		{"passphrase/denied", "passphrase", true, false, "os_approval_required", "", "devtools vault unlock --passphrase-stdin"},
		// A sentinel reused by a serialization guard never reached a key store.
		{"guard/keychain", "keychain", false, false, "unknown", "", "devtools vault status"},
		// The failure's origin is known even when the stored protection is not.
		{"no-slot", "", true, false, "os_approval_required", "", "devtools vault status"},
	}
	for _, row := range rows {
		// A DPAPI slot cannot exist on a macOS host; the reason follows the host.
		if row.backend == "dpapi" && onKeychain {
			continue
		}
		// Only a Keychain refusal is resolved by allowing the OS prompt. Linux
		// reports that as key_interaction_required and uses this code for peer and
		// D-Bus refusals, and Windows never prompts, so --interactive cannot help.
		// A Linux request that allowed the prompt can be refused by dismissing it.
		if row.marked && !onKeychain && !(row.interactive && vault.NativeBackend() == "secret-service") {
			row.reason = "os_access_denied"
			if row.backend != "" && row.backend != "passphrase" {
				row.message, row.argv = windowsMessage, "devtools vault status"
			}
		}
		root := privateTempDir(t)
		if row.backend != "" {
			writeKeySlot(t, root, row.backend)
		}
		cause := error(vault.ErrDenied)
		if row.marked {
			cause = vault.MarkKeyStoreFailure(cause, row.interactive)
		}
		e := VaultError(context.Background(), cause)
		Recover(e, root, "example", "", "", protocol.InvocationContext{})
		wantMessage := row.message
		if wantMessage == "" {
			wantMessage = "The OS key store denied or canceled access to this vault's key. Review its access permission and any authentication prompt before retrying."
		}
		got := pinnedRemedyOf(t, e)
		reason, _ := e.Details["reason"].(string)
		if e.Code != "key_access_denied" || e.Message != wantMessage || reason != row.reason || got.argv != row.argv {
			t.Errorf("%s: code=%s reason=%q argv=%q message=%q", row.name, e.Code, reason, got.argv, e.Message)
		}
		if !errors.Is(cause, vault.ErrDenied) {
			t.Errorf("%s: marking lost the sentinel", row.name)
		}
		// The public error is what installed scenarios and agents read.
		public := protocol.Public(e, "vault unlock")
		if public.Details["reason"] != row.reason {
			t.Errorf("%s: public reason %v, want %s", row.name, public.Details["reason"], row.reason)
		}
		body, err := json.Marshal(public)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			Details struct {
				Remedies []struct {
					Argv []string `json:"argv"`
				} `json:"remedies"`
			} `json:"details"`
		}
		if err = json.Unmarshal(body, &decoded); err != nil {
			t.Fatal(err)
		}
		if len(decoded.Details.Remedies) != 1 || strings.Join(decoded.Details.Remedies[0].Argv, " ") != row.argv {
			t.Errorf("%s: public remedies %s, want %s", row.name, body, row.argv)
		}
	}
}
