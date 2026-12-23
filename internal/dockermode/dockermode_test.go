//go:build !windows

package dockermode

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func shortDir(t *testing.T) string {
	t.Helper()
	// Unix socket paths are short on macOS; t.TempDir may exceed the limit.
	directory, err := os.MkdirTemp("/tmp", "dvt-mode-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

func fakeEngine(t *testing.T, api string) string {
	t.Helper()
	path := filepath.Join(shortDir(t), "docker.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"ApiVersion": api, "Version": "x"})
		case "/info":
			_ = json.NewEncoder(w).Encode(map[string]string{"ID": "engine-1"})
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return path
}

func TestCheckEngine(t *testing.T) {
	recreate := []string{"docker", "compose", "-p", "p1", "up", "-d", "--wait", "docker-control"}
	for _, tc := range []struct {
		name, api, code string
	}{
		{"current", "1.54", ""},
		{"lower bound", "1.48", ""},
		{"numeric minor", "1.100", ""},
		{"too old", "1.47", "api_too_old"},
		{"garbled", "v1", "api_too_old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, condition := CheckEngine(context.Background(), NewEngineClient(fakeEngine(t, tc.api)), recreate)
			if tc.code == "" {
				if condition != nil || engine.ID != "engine-1" || engine.APIVersion != tc.api {
					t.Fatalf("%+v %+v", engine, condition)
				}
				return
			}
			if condition == nil || condition.Code != tc.code || condition.Detected != tc.api || strings.Join(condition.Next, " ") != strings.Join(recreate, " ") {
				t.Fatalf("%+v", condition)
			}
		})
	}
	t.Run("not mounted", func(t *testing.T) {
		directory := shortDir(t)
		// A bind of a missing host path leaves an empty directory instead.
		for path, detected := range map[string]string{filepath.Join(directory, "none.sock"): "missing", directory: "not a socket"} {
			_, condition := CheckEngine(context.Background(), NewEngineClient(path), recreate)
			if condition == nil || condition.Code != "socket_missing" || !strings.HasPrefix(condition.Detected, detected) || !strings.Contains(condition.Message, "DVT_DOCKER_SOCKET") {
				t.Fatalf("%s: %+v", path, condition)
			}
		}
	})
	t.Run("group", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root opens any socket")
		}
		path := fakeEngine(t, "1.54")
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		// Owner permission is removed so this process is outside the allowed set.
		if err := os.Chmod(path, 0o060); err != nil {
			t.Fatal(err)
		}
		info, _ := os.Stat(path)
		group, _ := socketGroup(info)
		_, condition := CheckEngine(context.Background(), NewEngineClient(path), recreate)
		if condition == nil || condition.Code != "socket_group" || !strings.Contains(condition.Message, "DVT_DOCKER_GID=") || condition.Detected != strconv.Itoa(group) {
			t.Fatalf("%+v", condition)
		}
	})
}

// A request that was sent and never answered may have taken effect; one that
// could not be sent has not.
func TestCallTellsALostAnswerFromNoService(t *testing.T) {
	path := filepath.Join(shortDir(t), "control.sock")
	if err := Call(context.Background(), path, Request{Op: "up"}, nil); err == nil || errors.Is(err, ErrLost) {
		t.Fatalf("no service: %v", err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_, _ = conn.Read(make([]byte, 4096))
		_ = conn.Close()
	}()
	if err := Call(context.Background(), path, Request{Op: "up"}, nil); !errors.Is(err, ErrLost) {
		t.Fatalf("answer lost: %v", err)
	}
}

func TestControlChannelRefusesBeforeEffects(t *testing.T) {
	path := filepath.Join(shortDir(t), "control.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	ready := make(chan struct{})
	done := make(chan error, 1)
	finished := make(chan error, 1)
	handle := func(ctx context.Context, r Request) (any, error) {
		calls.Add(1)
		switch r.Op {
		case "down":
			return nil, &Failure{Code: "engine_unreachable", Message: "no engine", Next: []string{"dvt", "docker", "serve", "check"}}
		case "run":
			// Outlives the client: the operation keeps the service's context.
			select {
			case <-time.After(300 * time.Millisecond):
				finished <- ctx.Err()
			case <-ctx.Done():
				finished <- ctx.Err()
			}
		}
		return map[string]any{"op": r.Op, "request_id": r.RequestID, "commands": r.Commands}, nil
	}
	go func() {
		done <- Serve(ctx, path, "p1", func(context.Context) Status { calls.Add(1); return Status{Role: RoleController, Project: "p1"} }, handle, func() { close(ready) })
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	var refusal *Refusal
	if _, err := Probe(ctx, path, "p2"); !errors.As(err, &refusal) || refusal.Code != "project_mismatch" {
		t.Fatalf("other project: %v", err)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte(`{"op":"remove"}` + "\n"))
	line := make([]byte, 512)
	n, _ := conn.Read(line)
	_ = conn.Close()
	if !strings.Contains(string(line[:n]), "invalid_request") {
		t.Fatalf("unknown op: %s", line[:n])
	}
	var out map[string]any
	if err := Call(ctx, path, Request{Op: "up", Project: "p2", RequestID: "r1", Commands: []string{"api"}}, &out); !errors.As(err, &refusal) || refusal.Code != "project_mismatch" {
		t.Fatalf("lifecycle for other project: %v", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("refused requests computed status %d times", n)
	}
	if status, err := Probe(ctx, path, "p1"); err != nil || status.Project != "p1" || calls.Load() != 1 {
		t.Fatalf("same project: %+v %v %d", status, err, calls.Load())
	}
	if err := Call(ctx, path, Request{Op: "up", Project: "p1", RequestID: "r1", Commands: []string{"api"}}, &out); err != nil || out["request_id"] != "r1" || out["op"] != "up" {
		t.Fatalf("up: %+v %v", out, err)
	}
	var failure *Failure
	if err := Call(ctx, path, Request{Op: "down", Commands: []string{"api"}}, &out); !errors.As(err, &failure) || failure.Code != "engine_unreachable" || len(failure.Next) != 4 {
		t.Fatalf("failure: %v", err)
	}
	short, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	if err := Call(short, path, Request{Op: "run", Commands: []string{"job"}}, &out); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("client gave up: %v", err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("operation was cancelled with its client: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not finish")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode: %v %v", info, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceReadability(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads files regardless of their mode")
	}
	root := t.TempDir()
	for _, name := range []string{"devtools.toml", "compose.yaml", ".env", "app.env"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("A=1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if c := CheckWorkspace(root, []string{"src"}); c != nil {
		t.Fatalf("readable checkout: %+v", c)
	}
	if err := os.Remove(filepath.Join(root, "devtools.toml")); err != nil {
		t.Fatal(err)
	}
	if c := CheckWorkspace(root, nil); c == nil || c.Code != "workspace_missing" {
		t.Fatalf("missing config: %+v", c)
	}
	unused := func(context.Context, ...string) ([]byte, error) { return nil, errors.New("not reached") }
	if _, c := ReadProject(context.Background(), unused, root, "p1", nil); c == nil || strings.Join(c.Next, " ") != "docker compose -p p1 up -d --wait" {
		t.Fatalf("missing config guidance: %+v", c)
	}
	if err := os.WriteFile(filepath.Join(root, "devtools.toml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "src"), 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "src"), 0o755) })
	if c := CheckWorkspace(root, []string{"src"}); c == nil || strings.Join(c.Next, " ") != "chmod a+rX src" {
		t.Fatalf("unreadable watch directory: %+v", c)
	}
	// A directory others may not enter hides what is below it; the fix is on
	// that directory, not on the path below.
	if err := os.Chmod(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "src", "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "src"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := CheckWorkspace(root, []string{"src/inner"}); c == nil || strings.Join(c.Next, " ") != "chmod a+rX src" {
		t.Fatalf("unsearchable parent: %+v", c)
	}
	if err := exec.Command("chmod", "a+rX", filepath.Join(root, "src")).Run(); err != nil {
		t.Fatal(err)
	}
	if c := CheckWorkspace(root, []string{"src/inner"}); c != nil {
		t.Fatalf("after following the guidance: %+v", c)
	}
	if err := os.Chmod(filepath.Join(root, "compose.yaml"), 0o200); err != nil {
		t.Fatal(err)
	}
	if c := CheckWorkspace(root, nil); c == nil || c.Code != "workspace_unreadable" || strings.Join(c.Next, " ") != "chmod a+r compose.yaml" {
		t.Fatalf("unreadable compose file: %+v", c)
	}
	_ = os.Chmod(filepath.Join(root, "compose.yaml"), 0o644)

	// An env_file is only named by Compose; its message is parsed.
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI is not installed")
	}
	if out, err := exec.Command("docker", "compose", "version").CombinedOutput(); err != nil {
		t.Skipf("docker compose is not available: %s", out)
	}
	if err := os.WriteFile(filepath.Join(root, "compose.yaml"), []byte("services:\n  api:\n    image: busybox\n    profiles: [managed]\n    env_file: app.env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "app.env"), 0o200); err != nil {
		t.Fatal(err)
	}
	_, err := ComposeCLI(context.Background(), "compose", "--project-directory", root, "--profile", "managed", "config", "--format", "json")
	if err == nil {
		t.Fatal("Compose read an unreadable env_file")
	}
	if c := ComposeFailure(root, err.Error()); c.Code != "workspace_unreadable" || strings.Join(c.Next, " ") != "chmod a+r app.env" {
		t.Fatalf("env_file: %+v from %v", c, err)
	}
	_ = os.Chmod(filepath.Join(root, "app.env"), 0o644)
	if err := os.Mkdir(filepath.Join(root, "conf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "conf", "app.env"), []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "compose.yaml"), []byte("services:\n  api:\n    image: busybox\n    profiles: [managed]\n    env_file: conf/app.env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "conf"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "conf"), 0o755) })
	_, err = ComposeCLI(context.Background(), "compose", "--project-directory", root, "--profile", "managed", "config", "--format", "json")
	if c := ComposeFailure(root, errorText(err)); c.Code != "workspace_unreadable" || strings.Join(c.Next, " ") != "chmod a+rX conf" {
		t.Fatalf("env_file below an unsearchable directory: %+v from %v", c, err)
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestRecordReplacesAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	if _, err := ReadRecord(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent record: %v", err)
	}
	for _, code := range []string{"socket_group", ""} {
		record := Record{Project: "p1", PID: 1, CheckedAt: time.Now().UTC()}
		if code != "" {
			record.Condition = &Condition{Code: code, Next: []string{"x"}}
		}
		if err := WriteRecord(path, record); err != nil {
			t.Fatal(err)
		}
		got, err := ReadRecord(path)
		if err != nil || got.Project != "p1" || (code == "") != (got.Condition == nil) {
			t.Fatalf("%+v %v", got, err)
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}
