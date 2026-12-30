package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/dockermode"
)

// TestDockerServiceReadiness runs a Docker mode service command and checks
// that readiness follows the running process, not a leftover record.
func TestDockerServiceReadiness(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Docker mode services run inside the Linux image")
	}
	for _, role := range []string{"serve", "controller"} {
		for _, long := range []bool{false, true} {
			t.Run(role+"/long_root="+strconv.FormatBool(long), func(t *testing.T) {
				root := privateTempDir(t)
				if long {
					// Longer than any Unix socket path limit, as on macOS runners.
					root = filepath.Join(root, strings.Repeat("r", 120))
					if err := os.MkdirAll(root, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				testDockerService(t, role, root)
			})
		}
	}
}

// dockerFixture is a checkout with one managed command, a fake engine and a
// fake Compose CLI whose output follows the files in the checkout.
type dockerFixture struct {
	root, workspace string
	api             atomic.Value
	delay           atomic.Int64
	// gateway is the port the gateway listens on; published is the host port
	// the engine reports for it, or zero.
	gateway   int
	published atomic.Int64
}

// config writes devtools.toml with the fixture's gateway port.
func (f *dockerFixture) config(t *testing.T, body string) {
	t.Helper()
	f.write(t, "devtools.toml", body+"[ingress]\nport = "+strconv.Itoa(f.gateway)+"\n")
}

func newDockerFixture(t *testing.T, root string) *dockerFixture {
	t.Helper()
	f := &dockerFixture{root: root, workspace: filepath.Join(privateTempDir(t), "checkout")}
	f.api.Store("1.54")
	if err := os.MkdirAll(filepath.Join(f.workspace, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	free, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	f.gateway = free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	f.config(t, "profile = \"app\"\n[commands.api]\ncompose = { service = \"api\" }\nvars = [\"API_URL\"]\n")
	f.write(t, "compose.yaml", "services: {}\n")
	f.write(t, ".env", "TAG=1\n")
	return f
}

// write replaces a file atomically, as editors do.
func (f *dockerFixture) write(t *testing.T, name, body string) {
	t.Helper()
	temporary := filepath.Join(f.workspace, "."+name+".tmp")
	if err := os.WriteFile(temporary, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temporary, filepath.Join(f.workspace, name)); err != nil {
		t.Fatal(err)
	}
}

func (f *dockerFixture) compose(ctx context.Context, args ...string) ([]byte, error) {
	select {
	case <-time.After(time.Duration(f.delay.Load())):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// The resolved model embeds .env, so its hash changes with it.
	env, err := os.ReadFile(filepath.Join(f.workspace, ".env"))
	if err != nil {
		return nil, fmt.Errorf("exit status 1: open %s: permission denied", filepath.Join(f.workspace, ".env"))
	}
	return []byte(fmt.Sprintf(`{"name":"p1","x-env":%q,"services":{
  "devtools":{"image":"devtools","command":null,"entrypoint":null,"networks":{"default":null},"volumes":[{"type":"volume","source":"state","target":"/var/lib/devtools","volume":{}}]},
  "api":{"profiles":["managed"],"image":"busybox","command":null,"entrypoint":null,"networks":{"default":null},
    "develop":{"watch":[{"path":%q,"action":"sync","target":"/app"}]}}},
  "volumes":{"state":{"name":"p1_state"}},"networks":{"default":{"name":"p1_default"}}}`, env, filepath.Join(f.workspace, "app"))), nil
}

// engine serves the two Engine API calls the controller makes.
func (f *dockerFixture) engine(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "dvt-engine-")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "docker.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if version, rest, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/"); ok && strings.HasPrefix(version, "v1.") {
			path = "/" + rest
		}
		switch path {
		case "/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"ApiVersion": f.api.Load().(string), "Version": "29.4.1"})
		case "/info":
			_ = json.NewEncoder(w).Encode(map[string]string{"ID": "engine-1"})
		case "/containers/json":
			_, _ = io.WriteString(w, `[{"Id":"gateway","State":"running","Labels":{"com.docker.compose.project":"p1","com.docker.compose.service":"devtools"}}]`)
		case "/containers/gateway/json":
			bindings := "null"
			if port := f.published.Load(); port != 0 {
				bindings = fmt.Sprintf(`[{"HostIp":"127.0.0.1","HostPort":"%d"}]`, port)
			}
			fmt.Fprintf(w, `{"Id":"gateway","State":{"Status":"running","Running":true},"NetworkSettings":{"Ports":{"%d/tcp":%s}}}`, f.gateway, bindings)
		case "/volumes":
			_, _ = io.WriteString(w, `{"Volumes":[]}`)
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = os.RemoveAll(directory)
	})
	return path
}

func (f *dockerFixture) app(t *testing.T, engine string) *App {
	app := testApp(t)
	app.dockerCompose = f.compose
	app.engineSocket = engine
	return app
}

func cleanupDockerSockets(t *testing.T, root string) {
	t.Cleanup(func() {
		// A long root's sockets live in a short private directory outside it;
		// the lock file stays there by design, so the test removes it.
		paths := testApp(t)
		paths.isolatedRoot = root
		for _, service := range dockerServices {
			if path, err := paths.dockerSocket(service, false); err == nil && !strings.HasPrefix(path, root) {
				_ = os.RemoveAll(filepath.Dir(path))
			}
		}
	})
}

// lockedBuffer lets the test read a service's output while it still writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type runningService struct {
	cancel           context.CancelFunc
	done             chan struct{}
	code             int
	out, diagnostics *lockedBuffer
}

func startDockerService(t *testing.T, app *App, root, role string, extra ...string) *runningService {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &runningService{cancel: cancel, done: make(chan struct{}), out: &lockedBuffer{}, diagnostics: &lockedBuffer{}}
	args := append([]string{"--format", "json", "--isolated-root", root, "docker", role}, extra...)
	go func() {
		s.code = app.Run(ctx, args, IO{In: strings.NewReader(""), Out: s.out, Err: s.diagnostics})
		close(s.done)
	}()
	t.Cleanup(func() { s.stop(t) })
	return s
}

func (s *runningService) stop(t *testing.T) int {
	t.Helper()
	s.cancel()
	<-s.done
	return s.code
}

// waitFor polls a check until it reports want or the deadline passes.
func waitFor(t *testing.T, s *runningService, check func() (int, string), want func(int, string) bool) (int, string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case <-s.done:
			t.Fatalf("service exited: %d %s %s", s.code, s.out.String(), s.diagnostics.String())
		default:
		}
		c, o := check()
		if want(c, o) {
			return c, o
		}
		if time.Now().After(deadline) {
			t.Fatalf("check never matched: %d %s", c, o)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func testDockerService(t *testing.T, role, root string) {
	// Callers select the root in argv. The serving and checking processes are
	// separate Apps, as they are separate processes in practice.
	f := newDockerFixture(t, root)
	server, client := f.app(t, f.engine(t)), testApp(t)
	cleanupDockerSockets(t, root)
	check := func() (int, string) {
		code, out, diagnostic := invoke(t, client, "", "--format", "json", "--isolated-root", root, "docker", role, "check")
		return code, out + diagnostic
	}
	if code, out := check(); code != 3 || !strings.Contains(out, `"docker_service_unavailable"`) || !strings.Contains(out, `"docker","compose","logs"`) {
		t.Fatalf("check before start: %d %s", code, out)
	}
	s := startDockerService(t, server, root, role, "--project", "p1", "--project-directory", f.workspace)
	// serve check goes on to the control channel, which is not running here;
	// reaching that step shows the devtools service answered.
	ready := func(c int, o string) bool {
		if role == "serve" {
			return c == 3 && strings.Contains(o, `"docker_control_unavailable"`)
		}
		return c == 0 && strings.Contains(o, `"role":"controller"`) && strings.Contains(o, `"pid":`+strconv.Itoa(os.Getpid()))
	}
	waitFor(t, s, check, ready)
	// A second instance must neither take over nor remove the live socket,
	// and its guidance must inspect the same isolated root.
	c, o, d := invoke(t, client, "", "--format", "json", "--isolated-root", root, "docker", role, "--project", "p1")
	var refused struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				Remedies []struct {
					Argv []string `json:"argv"`
				} `json:"remedies"`
			} `json:"details"`
		} `json:"error"`
	}
	if c != 3 || json.Unmarshal([]byte(o+d), &refused) != nil || refused.Error.Code != "docker_service_running" || len(refused.Error.Details.Remedies) != 1 {
		t.Fatalf("second instance: %d %s %s", c, o, d)
	}
	argv := refused.Error.Details.Remedies[0].Argv
	if len(argv) < 2 || argv[0] != "devtools" {
		t.Fatalf("remedy argv %q", argv)
	}
	if c, o, d := invoke(t, client, "", append([]string{"--format", "json"}, argv[1:]...)...); !ready(c, o+d) {
		t.Fatalf("suggested %q did not find the live service: %d %s %s", argv, c, o, d)
	}
	if code := s.stop(t); code != 0 || !strings.Contains(s.out.String(), `"stopped":true`) || !strings.Contains(s.diagnostics.String(), "ready") {
		t.Fatalf("service exit: %d %s %s", code, s.out.String(), s.diagnostics.String())
	}
	if c, o := check(); c != 3 || !strings.Contains(o, `"docker_service_unavailable"`) {
		t.Fatalf("check after stop: %d %s", c, o)
	}
}

type checkResult struct {
	raw  string
	Data struct {
		Item struct {
			Project  string                      `json:"project"`
			Revision dockermode.Revision         `json:"revision"`
			Commands []dockermode.ManagedCommand `json:"commands"`
			Control  dockermode.Status           `json:"control"`
		} `json:"item"`
	} `json:"data"`
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details struct {
			Reason string `json:"reason"`
			Facts  struct {
				State string `json:"state"`
			} `json:"facts"`
			Remedies []struct {
				Argv []string `json:"argv"`
			} `json:"remedies"`
		} `json:"details"`
	} `json:"error"`
}

// TestDockerModeBoot follows the first boot and the documented recoveries:
// serve check reports one broken condition with one command, following the
// command recovers the same project, and host edits show up on the next
// check without recreating either service.
func TestDockerModeBoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Docker mode services run inside the Linux image")
	}
	if os.Getuid() == 0 {
		t.Skip("root reads files regardless of their mode")
	}
	root := privateTempDir(t)
	f := newDockerFixture(t, root)
	cleanupDockerSockets(t, root)
	engine := f.engine(t)
	// The checking process reads the checkout with the same Compose CLI.
	client := f.app(t, engine)
	serveCheck := func() (int, checkResult) {
		t.Helper()
		code, out, diagnostic := invoke(t, client, "", "--format", "json", "--isolated-root", root, "docker", "serve", "check")
		var result checkResult
		if err := json.Unmarshal([]byte(out+diagnostic), &result); err != nil {
			t.Fatalf("serve check output: %v %s %s", err, out, diagnostic)
		}
		result.raw = out + diagnostic
		return code, result
	}
	serve := startDockerService(t, f.app(t, engine), root, "serve", "--project", "p1", "--project-directory", f.workspace)
	poll := func(want func(int, checkResult) bool) checkResult {
		t.Helper()
		var last checkResult
		waitFor(t, serve, func() (int, string) {
			code, result := serveCheck()
			last = result
			body, _ := json.Marshal(result)
			return code, string(body)
		}, func(code int, _ string) bool { return want(code, last) })
		return last
	}
	// No controller yet: the control channel is not ready, and the next
	// command reads its logs in this project.
	result := poll(func(code int, r checkResult) bool { return code == 3 && r.Error.Code == "docker_control_unavailable" })
	if argv := result.Error.Details.Remedies[0].Argv; strings.Join(argv, " ") != "docker compose -p p1 logs docker-control" {
		t.Fatalf("control unavailable remedy %q", argv)
	}

	// A controller whose engine socket is not mounted keeps serving and
	// reports the broken condition live.
	missing := startDockerService(t, f.app(t, filepath.Join(f.workspace, "no-such.sock")), root, "controller", "--project", "p1", "--project-directory", f.workspace)
	result = poll(func(code int, r checkResult) bool { return code == 3 && r.Error.Details.Reason == "socket_missing" })
	if argv := result.Error.Details.Remedies[0].Argv; strings.Join(argv, " ") != "docker compose -p p1 up -d --wait docker-control" || !strings.Contains(result.Error.Message, "DVT_DOCKER_SOCKET") {
		t.Fatalf("socket condition: %+v", result.Error)
	}
	if !strings.Contains(missing.diagnostics.String(), "DVT_DOCKER_SOCKET") {
		t.Fatalf("controller log has no condition line: %s", missing.diagnostics.String())
	}
	// When the controller stops, its last record still explains the failure.
	missing.stop(t)
	if code, r := serveCheck(); code != 3 || r.Error.Details.Reason != "socket_missing" || r.Error.Details.Facts.State != "recorded" || !strings.Contains(r.Error.Message, "not answering") || !shownTime.MatchString(r.Error.Message) {
		t.Fatalf("recorded condition: %d %s", code, r.raw)
	}

	// The recreated controller sees the engine; an old API is rejected by the
	// version the engine reports.
	f.api.Store("1.47")
	controller := startDockerService(t, f.app(t, engine), root, "controller", "--project", "p1", "--project-directory", f.workspace)
	result = poll(func(code int, r checkResult) bool { return code == 3 && r.Error.Details.Reason == "api_too_old" })
	if !strings.Contains(result.Error.Message, "1.47") || !strings.Contains(result.Error.Message, "1.48") {
		t.Fatalf("api condition: %+v", result.Error)
	}
	f.api.Store("1.48")
	result = poll(func(code int, _ checkResult) bool { return code == 0 })
	first := result.Data.Item
	if first.Project != "p1" || len(first.Commands) != 1 || first.Commands[0].Name != "api" || first.Commands[0].Service != "api" || strings.Join(first.Commands[0].Vars, ",") != "API_URL" || first.Control.Engine == nil || first.Control.Engine.ID != "engine-1" {
		t.Fatalf("first boot readiness: %+v", first)
	}

	// An unreadable workspace file names the file and one chmod; running that
	// command in the checkout recovers without recreating anything.
	if err := os.Chmod(filepath.Join(f.workspace, ".env"), 0o200); err != nil {
		t.Fatal(err)
	}
	result = poll(func(code int, r checkResult) bool {
		return code == 3 && r.Error.Details.Reason == "workspace_unreadable"
	})
	argv := result.Error.Details.Remedies[0].Argv
	if strings.Join(argv, " ") != "chmod a+r .env" {
		t.Fatalf("workspace remedy %q", argv)
	}
	command := exec.Command(argv[0], argv[1:]...)
	command.Dir = f.workspace
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%q: %v %s", argv, err, out)
	}
	poll(func(code int, _ checkResult) bool { return code == 0 })

	// Atomic host edits are read by the next check: both revisions follow
	// the files and the controller keeps its process.
	f.config(t, "profile = \"app\"\n[commands.api]\ncompose = { service = \"api\" }\nvars = [\"API_URL\", \"DEBUG\"]\n")
	f.write(t, ".env", "TAG=2\n")
	_, edited := serveCheck()
	next := edited.Data.Item
	if next.Revision.Config == first.Revision.Config || next.Revision.Model == first.Revision.Model || strings.Join(next.Commands[0].Vars, ",") != "API_URL,DEBUG" || next.Control.PID != first.Control.PID || next.Control.StartedAt != first.Control.StartedAt {
		t.Fatalf("edited revision not read: before %+v after %+v", first, next)
	}

	// Slow Compose reads are still live answers, also when checks overlap:
	// a request waiting for the read in progress keeps its own time bound.
	f.delay.Store(int64(6 * time.Second))
	type answer struct {
		code   int
		result checkResult
	}
	answers := make(chan answer, 2)
	for i := 0; i < 2; i++ {
		// Each check is its own process, so each gets its own App.
		app := f.app(t, engine)
		go func() {
			code, out, diagnostic := invoke(t, app, "", "--format", "json", "--isolated-root", root, "docker", "serve", "check")
			var result checkResult
			_ = json.Unmarshal([]byte(out+diagnostic), &result)
			result.raw = out + diagnostic
			answers <- answer{code, result}
		}()
		time.Sleep(time.Second)
	}
	for i := 0; i < 2; i++ {
		if a := <-answers; a.code != 0 || a.result.Data.Item.Control.PID != first.Control.PID {
			t.Fatalf("overlapping slow reads: %d %s", a.code, a.result.raw)
		}
	}
	f.delay.Store(0)

	// A client naming another project is refused before any effect.
	paths := testApp(t)
	paths.isolatedRoot = root
	controlPath, e := paths.dockerSocket(controlService, false)
	if e != nil {
		t.Fatal(e)
	}
	var refusal *dockermode.Refusal
	if _, err := dockermode.Probe(context.Background(), controlPath, "p2"); !errors.As(err, &refusal) || refusal.Code != "project_mismatch" {
		t.Fatalf("other project: %v", err)
	}
	controller.stop(t)
}
