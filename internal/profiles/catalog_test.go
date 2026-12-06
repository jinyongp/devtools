package profiles

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/tasks"
)

func writeStoredProfile(t *testing.T, data, domain, profile string) {
	t.Helper()
	directory := filepath.Join(data, domain)
	if err := tasks.PrivateDir(directory); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, hex.EncodeToString([]byte(profile))+".json")
	body := []byte(`{"version":1,"profile":"` + profile + `","envs":{},"keys":{}}`)
	if domain == "tasks" {
		body = []byte(`{"version":1,"profile":"` + profile + `","events":[],"receipts":{},"contexts":{}}`)
	}
	if err := writeProfileFixture(path, body); err != nil {
		t.Fatal(err)
	}
}

func writeProcessRecord(t *testing.T, data, profile string) {
	t.Helper()
	id := tasks.ID()
	directory := filepath.Join(data, "processes", id)
	if err := tasks.PrivateDir(directory); err != nil {
		t.Fatal(err)
	}
	record := services.Record{ID: id, Profile: profile, Directory: filepath.Join(data, "project"), Command: "web", Env: "local", State: "running"}
	if err := (services.Store{Data: data}).RestoreRecord(t.Context(), record); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogListsAllProfileSourcesOnceInOrder(t *testing.T) {
	data := privateTempDir(t)
	writeStoredProfile(t, data, "profiles", "zeta")
	writeStoredProfile(t, data, "profiles", "shared")
	writeStoredProfile(t, data, "tasks", "alpha")
	writeStoredProfile(t, data, "tasks", "shared")

	portStore := ports.Store{Directory: filepath.Join(data, "ports")}
	if err := portStore.Update(context.Background(), func(state *ports.State) (bool, *protocol.Error) {
		if _, registerErr := state.Register("port-only", filepath.Join(data, "port-project")); registerErr != nil {
			return false, registerErr
		}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	writeProcessRecord(t, data, "process-only")
	writeProcessRecord(t, data, "shared")

	items, err := (Catalog{Data: data}).Names(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"alpha", "port-only", "process-only", "shared", "zeta"}
	if !reflect.DeepEqual(items, want) {
		t.Fatalf("profiles mismatch: got %#v want %#v", items, want)
	}
	completed, completionErr := (Catalog{Data: data}).CompletionNames(context.Background())
	if completionErr != nil || !reflect.DeepEqual(completed, want) {
		t.Fatalf("completion lost a profile source: %v %v", completed, completionErr)
	}
}

func TestCompletionDoesNotInitializeProfileStorage(t *testing.T) {
	data := filepath.Join(privateTempDir(t), "missing")
	_, issue := (Catalog{Data: data}).CompletionNames(context.Background())
	if issue == nil {
		t.Fatal("unprepared storage was admitted")
	}
	if _, err := os.Lstat(data); !os.IsNotExist(err) {
		t.Fatal("completion created storage", err)
	}
}

func TestCatalogListDoesNotMigrateLegacyState(t *testing.T) {
	data := privateTempDir(t)
	directory := filepath.Join(data, "profiles")
	if err := tasks.PrivateDir(directory); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, hex.EncodeToString([]byte("passive"))+".json")
	if err := writeProfileFixture(path, []byte(`{"version":1,"profile":"passive","envs":{"local":true},"keys":{}}`)); err != nil {
		t.Fatal(err)
	}

	items, err := (Catalog{Data: data}).List(context.Background())
	if err == nil || err.Code != "migration_required" || len(items) != 0 {
		t.Fatalf("unexpected passive catalog result: %#v %v", items, err)
	}
	if _, err := os.Lstat(filepath.Join(directory, ".identity")); !os.IsNotExist(err) {
		t.Fatalf("profile list migrated legacy storage: %v", err)
	}
	body, readErr := os.ReadFile(path)
	if readErr != nil || string(body) != `{"version":1,"profile":"passive","envs":{"local":true},"keys":{}}` {
		t.Fatalf("profile list rewrote legacy data: %v", readErr)
	}
}

func TestPassivePresenceHoldsGateThroughPublication(t *testing.T) {
	data := privateTempDir(t)
	release, err := maintenance.AcquireExclusive(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	release()
	called := false
	failure := (Catalog{Data: data}).WithPresence(context.Background(), "new-profile", func(present bool) *protocol.Error {
		called = true
		if present {
			t.Fatal("empty namespace reported a collision")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		release, err := maintenance.AcquireExclusive(ctx, data)
		if err == nil {
			release()
			t.Fatal("namespace writer bypassed publication gate")
		}
		if err != context.DeadlineExceeded {
			t.Fatalf("writer: %v", err)
		}
		return nil
	})
	if failure != nil || !called {
		t.Fatal(failure)
	}
}

func TestInspectRuntimeMetadataForPartialProfile(t *testing.T) {
	data := privateTempDir(t)
	portStore := ports.Store{Directory: filepath.Join(data, "ports")}
	if err := portStore.Update(context.Background(), func(state *ports.State) (bool, *protocol.Error) {
		if _, registerErr := state.Register("runtime", filepath.Join(data, "runtime-project")); registerErr != nil {
			return false, registerErr
		}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	writeProcessRecord(t, data, "runtime")

	detail, err := (Catalog{Data: data}).Inspect(context.Background(), "runtime")
	if err != nil {
		t.Fatal(err)
	}
	if detail.Profile != "runtime" || detail.Values || detail.Tasks || detail.InstanceCount != 1 || detail.ProcessCount != 1 || detail.ActiveProcessCount != 1 {
		t.Fatalf("unexpected runtime summary: %#v", detail.Summary)
	}
	if len(detail.Envs) != 0 || len(detail.Variables) != 0 || len(detail.Secrets) != 0 || len(detail.TaskCounts) != 0 {
		t.Fatalf("unexpected stored metadata: %#v", detail)
	}
	if len(detail.Instances) != 1 || detail.Instances[0].Directory != filepath.Join(data, "runtime-project") {
		t.Fatalf("unexpected instances: %#v", detail.Instances)
	}
	if len(detail.Processes) != 1 || detail.Processes[0].Command != "web" || detail.Processes[0].Env != "local" || detail.Processes[0].State != "interrupted" {
		t.Fatalf("unexpected processes: %#v", detail.Processes)
	}
}

func TestCatalogRejectsMalformedProfileStorage(t *testing.T) {
	data := privateTempDir(t)
	directory := filepath.Join(data, "profiles")
	if err := tasks.PrivateDir(directory); err != nil {
		t.Fatal(err)
	}
	if err := writeProfileFixture(filepath.Join(directory, "not-hex.json"), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if _, err := (Catalog{Data: data}).Names(context.Background()); err == nil || err.Code != "invalid_storage" {
		t.Fatalf("expected invalid_storage, got %#v", err)
	}
}

func TestCatalogListRejectsCorruptTaskStorage(t *testing.T) {
	data := privateTempDir(t)
	directory := filepath.Join(data, "tasks")
	if err := tasks.PrivateDir(directory); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, hex.EncodeToString([]byte("broken"))+".json")
	if err := writeProfileFixture(path, []byte("{")); err != nil {
		t.Fatal(err)
	}
	if _, err := (Catalog{Data: data}).List(context.Background()); err == nil {
		t.Fatal("corrupt task storage was accepted by profile list")
	}
}

func TestCatalogRejectsNonPrivateProfileStorage(t *testing.T) {
	data := privateTempDir(t)
	directory := filepath.Join(data, "tasks")
	if err := tasks.PrivateDir(directory); err != nil {
		t.Fatal(err)
	}
	if err := makeProfileDirectoryPublic(directory); err != nil {
		t.Fatal(err)
	}
	if _, err := (Catalog{Data: data}).Names(context.Background()); err == nil || err.Code != "storage_error" {
		t.Fatalf("expected storage_error, got %#v", err)
	}
}

func TestCatalogUsesSharedMaintenanceGate(t *testing.T) {
	data := privateTempDir(t)
	writeStoredProfile(t, data, "profiles", "shared-read")
	release, err := maintenance.AcquireShared(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	items, apiErr := (Catalog{Data: data}).Names(ctx)
	if apiErr != nil {
		t.Fatalf("catalog blocked behind another shared reader: %v", apiErr)
	}
	if !reflect.DeepEqual(items, []string{"shared-read"}) {
		t.Fatalf("unexpected profiles: %#v", items)
	}
}
