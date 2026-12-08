package services

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

// Logical storage failures used to surface as operation=access_storage with
// reason=unknown, which hid which document or step rejected the request.
func TestLogicalStorageFailuresNameTheRejectingOperation(t *testing.T) {
	assertDetails := func(t *testing.T, e *protocol.Error, operation string) {
		t.Helper()
		if e == nil || e.Code != "io_error" || e.Message != "Cannot access private process storage." {
			t.Fatal("public storage error contract changed", e)
		}
		if e.Details["domain"] != "services" || e.Details["resource"] != "process_store" || e.Details["operation"] != operation || e.Details["reason"] != "invalid_storage" || e.Details["os_error"] != nil {
			t.Fatal(e.Details)
		}
	}

	t.Run("invalid stored attempt", func(t *testing.T) {
		s := Store{Data: privateTempDir(t)}
		id := tasks.ID()
		// UpdatedAt before CreatedAt is impossible for this build to write.
		now := time.Now().UTC()
		invalid := Attempt{Version: 1, ID: id, Action: "start", Profile: "app-a", Directory: s.Data, Command: "web", State: "failed", CreatedAt: now, UpdatedAt: now.Add(-time.Minute)}
		if err := writePrivate(s.attemptPath(id), invalid); err != nil {
			t.Fatal(err)
		}
		_, e := s.StoredAttempts()
		assertDetails(t, e, "validate_attempt")
	})

	t.Run("execution directory without record or archive proof", func(t *testing.T) {
		s := Store{Data: privateTempDir(t)}
		id := tasks.ID()
		// Private creation keeps the fixture valid under Windows ACL checks,
		// so the failure under test is the missing record, not the directory.
		if err := tasks.PrivateDir(s.root()); err != nil {
			t.Fatal(err)
		}
		if err := platformfs.MkdirPrivate(filepath.Join(s.root(), id)); err != nil {
			t.Fatal(err)
		}
		_, e := s.read(id)
		assertDetails(t, e, "resolve_missing_execution_record")
	})

	t.Run("execution directory that is not private", func(t *testing.T) {
		s := Store{Data: privateTempDir(t)}
		id := tasks.ID()
		if err := tasks.PrivateDir(s.root()); err != nil {
			t.Fatal(err)
		}
		// An ordinary directory is public on Unix and carries inherited ACLs on
		// Windows; either way the platform check must name its reason.
		if err := os.Mkdir(filepath.Join(s.root(), id), 0o755); err != nil {
			t.Fatal(err)
		}
		_, e := s.read(id)
		if e == nil || e.Code != "io_error" || e.Details["operation"] != "check_security" || e.Details["reason"] == "unknown" || e.Details["reason"] == nil {
			t.Fatal("unsafe directory lost its security reason", e)
		}
	})
}
