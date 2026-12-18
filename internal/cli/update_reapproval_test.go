package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/vault"
)

func writeUpdateKeySlot(t *testing.T, backend string) string {
	t.Helper()
	dir := filepath.Join(privateTempDir(t), "vault")
	root, err := platformfs.OpenRoot(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	root.Close()
	id, err := vault.NewID()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(vault.KeyFile{Format: vault.StorageVersion, VaultID: id, Backend: backend, Wrapped: []byte{1}})
	if err = maintenance.Write(filepath.Join(dir, "key-slot.json"), raw); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The step follows an update that changed the executable, whether the update
// finished or only its storage preparation needs attention, and nothing else.
func TestAnnounceKeychainReapprovalFollowsAChangedExecutable(t *testing.T) {
	directory := writeUpdateKeySlot(t, "keychain")
	unlock := "devtools vault unlock --interactive"
	has := func(actions any) bool {
		switch list := actions.(type) {
		case []protocol.Remedy:
			for _, remedy := range list {
				if strings.Join(remedy.Argv, " ") == unlock {
					return true
				}
			}
		}
		return false
	}
	for _, changed := range []bool{true, false} {
		result, failure := announceKeychainReapproval(map[string]any{"binary_changed": changed}, nil, "darwin", directory)
		if failure != nil || has(result.(map[string]any)["next_actions"]) != changed {
			t.Fatalf("binary_changed=%v: %v", changed, result)
		}
	}
	if result, _ := announceKeychainReapproval("not a report", nil, "darwin", directory); result != "not a report" {
		t.Fatalf("a result without a report was altered: %v", result)
	}
	for _, changed := range []bool{true, false} {
		pending := protocol.NewError("storage_upgrade_pending", "x", 3, map[string]any{
			"report":   map[string]any{"binary_changed": changed},
			"remedies": []protocol.Remedy{protocol.LocalAction([]string{"devtools", "update", "--resume"}, nil, "Resume.", "value_write").Remedy(protocol.InvocationContext{})},
		})
		_, failure := announceKeychainReapproval(nil, pending, "darwin", directory)
		remedies := failure.Details["remedies"].([]protocol.Remedy)
		if has(remedies) != changed || len(remedies) < 1 || strings.Join(remedies[0].Argv, " ") != "devtools update --resume" {
			t.Fatalf("binary_changed=%v remedies %+v", changed, remedies)
		}
	}
}

// Only a macOS user of the Keychain can be asked to approve an updated binary.
func TestUpdateAnnouncesKeychainReapprovalOnlyWhereItCanHappen(t *testing.T) {
	rows := []struct {
		name, goos, backend string
		want                bool
	}{
		{"macOS keychain vault", "darwin", "keychain", true},
		{"macOS passphrase vault", "darwin", "passphrase", false},
		{"macOS without a vault", "darwin", "", false},
		{"Linux secret service", "linux", "secret-service", false},
		{"Windows dpapi", "windows", "dpapi", false},
		{"Linux with a keychain slot is not a Keychain host", "linux", "keychain", false},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			directory := filepath.Join(t.TempDir(), "absent")
			if row.backend != "" {
				directory = writeUpdateKeySlot(t, row.backend)
			}
			actions := keychainReapprovalActions(row.goos, directory)
			if (len(actions) == 1) != row.want {
				t.Fatalf("actions %+v", actions)
			}
			if row.want {
				if got := strings.Join(actions[0].Argv, " "); got != "devtools vault unlock --interactive" {
					t.Fatalf("argv %q", got)
				}
				// The wording stays conditional: whether a prompt appears is the OS's
				// decision, not something the update observed.
				if !strings.Contains(actions[0].Message, "may ask") {
					t.Fatalf("message claims a prompt will appear: %s", actions[0].Message)
				}
			}
		})
	}
}
