package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/services"
)

func runBoundaryCommand(t *testing.T) []string {
	t.Helper()
	t.Setenv("DEVTOOLS_TEST_RUN_BOUNDARY", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{executable, "-test.run=^TestWindowsRunBoundaryChild$", "--"}
}
func TestWindowsRunBoundaryChild(t *testing.T) {
	if os.Getenv("DEVTOOLS_TEST_RUN_BOUNDARY") != "1" {
		return
	}
	fmt.Printf("%s|", os.Getenv("LEVEL"))
	past := false
	for _, arg := range os.Args[1:] {
		if !past {
			if arg == "--" {
				past = true
			}
			continue
		}
		fmt.Printf("<%s>", arg)
	}
	os.Exit(0)
}

func TestWindowsRestartPreservesRunningProcessOnInvalidBatch(t *testing.T) {
	app, root := testApp(t), privateTempDir(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal([]string{executable, "__launcher-test-app", filepath.Join(root, "observed.json")})
	config := filepath.Join(root, "devtools.toml")
	if err := os.WriteFile(config, []byte("profile='windows-invocation'\n[commands.web]\nexec="+string(args)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, out, diagnostic := invoke(t, app, "", "process", "start", "web", "--dir", root)
	var started struct {
		Data struct{ Item services.Record }
	}
	if err := json.Unmarshal([]byte(out), &started); err != nil || code != 0 || started.Data.Item.State != "running" {
		t.Fatalf("test start: %d %s %s (%v)", code, out, diagnostic, err)
	}
	id := started.Data.Item.ID
	t.Cleanup(func() {
		code, _, diagnostic := invoke(t, app, "", "process", "stop", id)
		if code != 0 {
			t.Errorf("stop test process: %d %s", code, diagnostic)
		}
	})
	if err := os.WriteFile(filepath.Join(root, "fixture.cmd"), []byte("@exit /b 0\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bad := "profile='windows-invocation'\n[commands.web]\nexec=['./fixture.cmd', '50% complete']\n"
	if err := os.WriteFile(config, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{{"doctor", "--dir", root, "--mode", "managed", "--check", "web"}, {"process", "restart", id}, {"project", "restart", "web", "--dir", root}} {
		code, out, diagnostic := invoke(t, app, "", argv...)
		if code == 0 || out != "" || !strings.Contains(diagnostic, "Windows batch argument 1") || strings.Contains(diagnostic, "50% complete") {
			t.Fatalf("%v: %d %s %s", argv, code, out, diagnostic)
		}
		code, out, diagnostic = invoke(t, app, "", "process", "status", id)
		if err := json.Unmarshal([]byte(out), &started); err != nil || code != 0 || started.Data.Item.State != "running" || started.Data.Item.ID != id || started.Data.Item.EndedAt != nil {
			t.Fatalf("invalid replacement changed old execution: %d %s %s (%v)", code, out, diagnostic, err)
		}
	}
}

func TestWindowsDoctorChecksReadinessInvocationWithoutExecuting(t *testing.T) {
	app, root := testApp(t), privateTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "probe.ps1"), []byte("exit 0\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config := "profile='windows-invocation'\n[commands.web]\nexec=" + fixtureExec(t, "true") + "\n[commands.web.ready]\nexec=['./probe.ps1.']\n"
	if err := os.WriteFile(filepath.Join(root, "devtools.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, out, diagnostic := invoke(t, app, "", "doctor", "--dir", root, "--mode", "managed", "--check", "web")
	if code != 3 || out != "" || !strings.Contains(diagnostic, "readiness_executable") || !strings.Contains(diagnostic, "-File explicitly") {
		t.Fatalf("doctor did not diagnose readiness invocation: %d %s %s", code, out, diagnostic)
	}
}
