package execution

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
)

func TestWindowsManagedBridgePreflightBeforePortProbe(t *testing.T) {
	dir := t.TempDir()
	bridge := filepath.Join(dir, "wsl.exe")
	if err := os.WriteFile(bridge, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	command := Command{Project: project.Context{Profile: "app", Root: dir, Ports: map[string]project.Port{"web": {}}}, Name: "web", Exec: []string{bridge}, Directory: dir, Serve: []string{"web"}}
	probes := 0
	dependencies := Dependencies{Ports: ports.Store{Directory: filepath.Join(dir, "ports"), Probe: func(int) (bool, *protocol.Error) { probes++; return true, nil }}, PortDefaults: []int{23000, 23100}}
	failure := Preflight(context.Background(), command, dependencies, os.Environ())
	if failure == nil || failure.Code != "requirements_failed" || !hasCauseCode(failure, "unsupported_platform") || probes != 0 {
		t.Fatalf("managed bridge reached port probe: %v probes=%d", failure, probes)
	}
	if _, err := os.Stat(dependencies.Ports.Directory); !os.IsNotExist(err) {
		t.Fatalf("managed bridge preflight created port state: %v", err)
	}
}

func TestWindowsInvalidInvocationDoesNotAllocatePort(t *testing.T) {
	dir := privateTempDir(t)
	batch := filepath.Join(dir, "fixture.cmd")
	if err := os.WriteFile(batch, []byte("@exit /b 0\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	extensions := ".CMD"
	command := Command{
		Project: project.Context{Profile: "app", Root: dir, Ports: map[string]project.Port{"web": {}}},
		Name:    "web", Directory: dir, Exec: []string{filepath.Join(dir, "fixture")}, ExtraArgs: []string{"50% complete"},
		Serve: []string{"web"}, Bind: map[string]project.Binding{"PATHEXT": {Template: &extensions}},
	}
	store := ports.Store{Directory: filepath.Join(dir, "ports"), Probe: func(int) (bool, *protocol.Error) { return true, nil }}
	dependencies := Dependencies{ValuesDirectory: filepath.Join(dir, "profiles"), Ports: store, PortDefaults: []int{23000, 23100}}
	parent := []string{"PATHEXT=.EXE"}
	_, failure := PrepareInput(context.Background(), command, dependencies, parent, PlanOptions{Mode: "managed"})
	if failure == nil || failure.Code != "invalid_argument" {
		t.Fatalf("unlaunchable batch not rejected: %v", failure)
	}
	state, err := store.Read()
	if err != nil || len(state.Instances) != 0 || len(state.Assignments) != 0 {
		t.Fatalf("invalid invocation allocated port state: %#v %v", state, err)
	}
}
