package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/vault"
)

// A native setup refused without OS prompts has created nothing, so the next
// step is the same setup with prompts allowed. Windows has no prompt to allow,
// and a refusal that already allowed prompts is not answered with the same call.
func TestVaultInitializationDenialOffersInteractiveRetry(t *testing.T) {
	// A Linux denial is a peer or D-Bus refusal; only a Keychain refusal is
	// resolved by allowing the prompt.
	deniedWant := "devtools vault status"
	if vault.NativeBackend() == "keychain" {
		deniedWant = "devtools vault init --interactive"
	}
	rows := []struct {
		name        string
		interactive bool
		marked      bool
		cause       error
		want        string
	}{
		{"denied", false, true, vault.ErrDenied, deniedWant},
		{"interaction required", false, true, vault.ErrInteractionRequired, "devtools vault init --interactive"},
		{"prompt already allowed", true, true, vault.ErrDenied, "devtools vault status"},
		{"not from a key store", false, false, vault.ErrDenied, "devtools vault status"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if vault.NativeBackend() == "dpapi" {
				t.Skip("Windows key protection has no prompt for --interactive to allow")
			}
			directory := filepath.Join(privateTempDir(t), "vault")
			cause := row.cause
			if row.marked {
				cause = vault.MarkKeyStoreFailure(cause, row.interactive)
			}
			e := vaultInitializationError(context.Background(), directory, vault.NativeBackend(), cause)
			got := ""
			if remedies, ok := e.Details["remedies"].([]protocol.Remedy); ok && len(remedies) == 1 {
				got = strings.Join(remedies[0].Argv, " ")
			}
			if got != row.want {
				t.Fatalf("remedy %q, want %q (%v)", got, row.want, e.Details)
			}
		})
	}
}

// A prompt wait that ran out is answered with the same explicit setup, even
// though the request already allowed the prompt.
func TestVaultInitializationPromptTimeoutOffersTheSameSetupAgain(t *testing.T) {
	directory := filepath.Join(privateTempDir(t), "vault")
	cause := vault.MarkKeyStoreFailure(vault.MarkInteractionTimeout(vault.ErrUnavailable), true)
	e := vaultInitializationError(context.Background(), directory, "secret-service", cause)
	remedies, _ := e.Details["remedies"].([]protocol.Remedy)
	if e.Code != "key_backend_unavailable" || e.Details["reason"] != "interaction_timeout" || len(remedies) != 1 || strings.Join(remedies[0].Argv, " ") != "devtools vault init --interactive" {
		t.Fatalf("code %s details %v", e.Code, e.Details)
	}
	if strings.Contains(e.Message, "passphrase") {
		t.Fatalf("a timed-out prompt was answered with a protection change: %s", e.Message)
	}
}

// Resuming a protection change needs the permission the first attempt lacked.
func TestRewrapResumeKeepsOSPromptPermission(t *testing.T) {
	scope := protocol.InvocationContext{}
	join := func(from, target string) string {
		return strings.Join(rewrapRemedy(scope, "00000000-0000-4000-8000-000000000000", from, target, true).Argv, " ")
	}
	if vault.NativeBackend() == "dpapi" {
		if got := join("passphrase", "dpapi"); strings.Contains(got, "--interactive") {
			t.Fatalf("Windows has no prompt to allow: %s", got)
		}
		return
	}
	native := vault.NativeBackend()
	for _, row := range []struct {
		from, target string
		want         bool
	}{
		{"passphrase", native, true},
		{native, "passphrase", true},
		{native, native, true},
		{"passphrase", "passphrase", false},
	} {
		if got := strings.Contains(join(row.from, row.target), " --interactive"); got != row.want {
			t.Errorf("%s -> %s: interactive=%v, want %v", row.from, row.target, got, row.want)
		}
	}
}
