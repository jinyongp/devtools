package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/dockerctl"
	"github.com/jinyongp/devtools/internal/lifecycle"
	"github.com/jinyongp/devtools/internal/protocol"
)

func TestDockerPartialFailureIsAnError(t *testing.T) {
	next := []string{"docker", "compose", "-p", "p1", "exec", "devtools", "dvt", "project", "logs", "api"}
	docker := dockerctl.Result{Items: []dockerctl.Item{{Command: "db", Status: dockerctl.StatusStarted, Changed: true}, {Command: "api", Status: dockerctl.StatusFailed, Reason: "not ready", Next: next}, {Command: "worker", Status: dockerctl.StatusHeld, Reason: "api is not ready", Next: next}}}
	out := dockerLifecycleOutput{Docker: docker, Result: lifecycle.Result{Action: "up", Items: []lifecycle.Item{
		{Command: "db", Status: "ready", Changed: true},
		{Command: "api", Status: "failed", Condition: &lifecycle.Condition{Code: "docker_start_failed", Message: "not ready", Details: map[string]any{}}},
	}}}
	e := dockerBatchFailure(out)
	if e == nil || e.Code != "project_operation_failed" || e.ExitCode != 3 || e.Details["effects"] != "partial" {
		t.Fatalf("%+v", e)
	}
	if r := e.Details["remedies"].([]protocol.Remedy); len(r) != 1 || !slices.Equal(r[0].Argv, next) || r[0].Effect != "read" {
		t.Fatalf("%+v", r)
	}
	out.Items = out.Items[:1]
	if e := dockerBatchFailure(out); e != nil {
		t.Fatal(e)
	}
}

// dockerClient runs client commands the way docker compose exec does.
func dockerClient(t *testing.T, app *App, root string) func(args ...string) (int, string) {
	return func(args ...string) (int, string) {
		t.Helper()
		code, out, diagnostic := invoke(t, app, "", append([]string{"--format", "json", "--isolated-root", root}, args...)...)
		return code, out + diagnostic
	}
}

// TestDockerGateway follows a first-time user from boot to a proxy address:
// the instance gets its name, a missing publication is explained with its
// fix, and the address answers over the exported CA with the command that
// starts the stopped service.
func TestDockerGateway(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Docker mode services run inside the Linux image")
	}
	root := privateTempDir(t)
	f := newDockerFixture(t, root)
	const config = "profile = \"app\"\n[commands.api]\ncompose = { service = \"api\" }\n[commands.host]\nexec = [\"true\"]\n[proxies.api]\nhost = \"api.${instance.alias}.${profile}.localhost\"\ncompose = { service = \"api\", port = 3000 }\n"
	f.config(t, config)
	cleanupDockerSockets(t, root)
	engine := f.engine(t)
	t.Setenv(dockerModeEnv, "1")
	t.Chdir(f.workspace)
	call := dockerClient(t, f.app(t, engine), root)
	startDockerService(t, f.app(t, engine), root, "controller", "--project", "p1", "--project-directory", f.workspace)
	serve := startDockerService(t, f.app(t, engine), root, "serve", "--project", "p1", "--project-directory", f.workspace)
	waitFor(t, serve, func() (int, string) { return call("docker", "serve", "check") }, func(code int, _ string) bool { return code == 0 })
	if out := serve.diagnostics.String(); strings.Count(out, "this project is named p1; to change it: docker compose -p p1 exec devtools dvt instance name NAME") != 1 {
		t.Fatalf("alias announcement: %s", out)
	}
	logged := func(want string) {
		t.Helper()
		waitFor(t, serve, func() (int, string) { return 0, serve.diagnostics.String() }, func(_ int, out string) bool { return strings.Count(out, want) == 1 })
	}

	// Ready without a host port; the address that needs one says how.
	publication := "ports: [\"127.0.0.1::" + strconv.Itoa(f.gateway) + "\"]"
	code, out := call("project", "status")
	if code != 0 || strings.Contains(out, `"url"`) || !strings.Contains(out, strings.ReplaceAll(publication, `"`, `\"`)) || !strings.Contains(out, `"docker","compose","-p","p1","up","-d","--wait","devtools"`) {
		t.Fatalf("unpublished gateway: %d %s", code, out)
	}
	logged(publication)
	// The fixture has no port translation: the host reaches the same port.
	f.published.Store(int64(f.gateway))
	origin := "https://api.p1.app.localhost:" + strconv.Itoa(f.gateway)
	if code, out := call("project", "status"); code != 0 || !strings.Contains(out, `"url":"`+origin+`"`) || !strings.Contains(out, `"next_actions":[]`) {
		t.Fatalf("project status: %d %s", code, out)
	}
	logged("serving api at " + origin)

	path := root + "/ca.pem"
	if code, out := call("proxy", "ca", "export", "--output", path); code != 0 {
		t.Fatalf("CA export: %d %s", code, out)
	}
	certificate, err := os.ReadFile(path)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(certificate) {
		t.Fatalf("exported CA: %v", err)
	}
	browser := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(f.gateway))
	}}}
	// Nothing answers for the service here, so the gateway explains it.
	response, err := browser.Get(origin + "/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadGateway || !strings.Contains(string(page), "docker compose -p p1 exec devtools dvt project up api") {
		t.Fatalf("stopped service: %d %s", response.StatusCode, page)
	}

	// The container runs no host command, and a name is refused only when
	// neither devtools.toml nor a record has it.
	if code, out := call("process", "start", "host"); code != 3 || !strings.Contains(out, `"host_command_in_docker_mode"`) {
		t.Fatalf("process start of a host command: %d %s", code, out)
	}
	if code, out := call("project", "down"); code != 0 {
		t.Fatalf("project down with nothing recorded: %d %s", code, out)
	}
	for _, words := range [][]string{{"project", "down"}, {"project", "status"}, {"project", "logs"}} {
		if code, out := call(append(words, "typo")...); code == 0 || !strings.Contains(out, `"command_not_found"`) {
			t.Fatalf("%v of an unknown command: %d %s", words, code, out)
		}
	}

	// An alias that cannot be a host name is refused with one that can.
	if code, out := call("instance", "name", "My_App"); code != 0 {
		t.Fatalf("instance name: %d %s", code, out)
	}
	suggested := `"dvt","instance","name","p1"`
	waitFor(t, serve, func() (int, string) { return call("docker", "serve", "check") }, func(code int, out string) bool {
		return code == 3 && strings.Contains(out, `"host_invalid"`) && strings.Contains(out, suggested)
	})
	if code, out := call("project", "status"); code != 0 || !strings.Contains(out, `"host_invalid"`) || !strings.Contains(out, suggested) {
		t.Fatalf("project status with an invalid alias: %d %s", code, out)
	}
	if code, out := call("instance", "name", "p1"); code != 0 {
		t.Fatalf("suggested name: %d %s", code, out)
	}
	waitFor(t, serve, func() (int, string) { return call("docker", "serve", "check") }, func(code int, _ string) bool { return code == 0 })

	// A new listener port cannot reach a running container.
	kept := f.gateway
	f.gateway++
	f.config(t, config)
	f.gateway = kept
	waitFor(t, serve, func() (int, string) { return call("docker", "serve", "check") }, func(code int, out string) bool {
		return code == 3 && strings.Contains(out, `"gateway_port_changed"`) && strings.Contains(out, `"--force-recreate","devtools"`)
	})
}

// TestDockerGatewayWithoutProxies checks that a project that only starts
// services is ready and is not asked to publish a port it does not need.
func TestDockerGatewayWithoutProxies(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Docker mode services run inside the Linux image")
	}
	for _, shared := range []bool{false, true} {
		t.Run("shared="+strconv.FormatBool(shared), func(t *testing.T) {
			root := privateTempDir(t)
			f := newDockerFixture(t, root)
			f.write(t, "devtools.toml", "profile = \"app\"\n[commands.api]\ncompose = { service = \"api\" }\n[ingress]\nport = "+strconv.Itoa(f.gateway)+"\nshared = "+strconv.FormatBool(shared)+"\n")
			cleanupDockerSockets(t, root)
			engine := f.engine(t)
			t.Setenv(dockerModeEnv, "1")
			t.Chdir(f.workspace)
			call := dockerClient(t, f.app(t, engine), root)
			startDockerService(t, f.app(t, engine), root, "controller", "--project", "p1", "--project-directory", f.workspace)
			serve := startDockerService(t, f.app(t, engine), root, "serve", "--project", "p1", "--project-directory", f.workspace)
			waitFor(t, serve, func() (int, string) { return call("docker", "serve", "check") }, func(code int, _ string) bool { return code == 0 })
			if code, out := call("project", "status"); code != 0 || strings.Contains(out, `"ingress"`) || !strings.Contains(out, `"next_actions":[]`) {
				t.Fatalf("project status: %d %s", code, out)
			}
			code, out := call("proxy", "ca", "export")
			if shared && (code != 3 || !strings.Contains(out, `"entrance_unused"`)) || !shared && code != 0 {
				t.Fatalf("CA export: %d %s", code, out)
			}
			if out := serve.diagnostics.String(); strings.Contains(out, "ports:") || strings.Contains(out, "cannot") {
				t.Fatalf("service log: %s", out)
			}
		})
	}
}
