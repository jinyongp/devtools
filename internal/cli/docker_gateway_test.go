package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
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

// TestDockerGateway follows a first-time user from boot to the dashboard:
// the instance gets its name, a missing publication is explained with its
// fix, the login link opens the dashboard over the exported CA, and expiry
// names the command that works from the host.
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
	client := f.app(t, engine)
	call := func(args ...string) (int, string) {
		t.Helper()
		code, out, diagnostic := invoke(t, client, "", append([]string{"--format", "json", "--isolated-root", root}, args...)...)
		return code, out + diagnostic
	}
	startDockerService(t, f.app(t, engine), root, "controller", "--project", "p1", "--project-directory", f.workspace)
	serve := startDockerService(t, f.app(t, engine), root, "serve", "--project", "p1", "--project-directory", f.workspace)
	waitFor(t, serve, func() (int, string) { return call("docker", "serve", "check") }, func(code int, _ string) bool { return code == 0 })
	if out := serve.diagnostics.String(); strings.Count(out, "this project is named p1; to change it: docker compose -p p1 exec devtools dvt instance name NAME") != 1 {
		t.Fatalf("alias announcement: %s", out)
	}

	// Ready without a host port; the command that needs one says how.
	code, out := call("dashboard")
	if code != 3 || !strings.Contains(out, `ports: [\"127.0.0.1::`+strconv.Itoa(f.gateway)+`\"]`) || !strings.Contains(out, `"docker","compose","-p","p1","up","-d","--wait","devtools"`) {
		t.Fatalf("unpublished gateway: %d %s", code, out)
	}
	// The fixture has no port translation: the host reaches the same port.
	f.published.Store(int64(f.gateway))

	var link struct {
		Data struct {
			Item struct {
				URL string `json:"url"`
			} `json:"item"`
		} `json:"data"`
	}
	code, out = call("dashboard")
	if err := json.Unmarshal([]byte(out), &link); code != 0 || err != nil {
		t.Fatalf("dashboard: %d %s %v", code, out, err)
	}
	address, err := url.Parse(link.Data.Item.URL)
	if err != nil {
		t.Fatal(err)
	}
	origin := "https://devtools.p1.app.localhost:" + strconv.Itoa(f.gateway)
	fragment, _ := url.ParseQuery(address.Fragment)
	if address.Scheme+"://"+address.Host != origin || fragment.Get("profile") != "app" || fragment.Get("token") == "" {
		t.Fatalf("login link address %s, profile %s", address.Host, fragment.Get("profile"))
	}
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
	send := func(method, path, body string, header map[string]string) (int, string) {
		t.Helper()
		request, _ := http.NewRequest(method, origin+path, strings.NewReader(body))
		for key, value := range header {
			request.Header.Set(key, value)
		}
		response, err := browser.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		content, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(content)
	}
	// The service learns its host port shortly after it is published.
	waitFor(t, serve, func() (int, string) { return send("GET", "/", "", nil) }, func(code int, _ string) bool { return code == 200 })
	const again = "docker compose -p p1 exec devtools dvt dashboard"
	if _, page := send("GET", "/", "", nil); !strings.Contains(page, `<meta name="login-command" content="`+again+`"`) {
		t.Fatalf("dashboard page: %s", page)
	}
	entry := `{"token":"` + fragment.Get("token") + `"}`
	if code, body := send("POST", "/session", entry, map[string]string{"Origin": "https://api.p1.app.localhost"}); code != 403 {
		t.Fatalf("foreign origin: %d %s", code, body)
	}
	code, body := send("POST", "/session", entry, map[string]string{"Origin": origin})
	var session struct {
		Token string `json:"token"`
	}
	if json.Unmarshal([]byte(body), &session) != nil || code != 200 || session.Token == "" {
		t.Fatalf("session: %d", code)
	}
	if code, body := send("POST", "/session", entry, map[string]string{"Origin": origin}); code != 401 || !strings.Contains(body, "Link expired. Run "+again) {
		t.Fatalf("reused link: %d %s", code, body)
	}
	if code, body := send("GET", "/api/profiles", "", map[string]string{"Authorization": "Bearer expired"}); code != 401 || !strings.Contains(body, "Session expired. Run "+again) {
		t.Fatalf("expired session: %d %s", code, body)
	}
	if code, _ := send("POST", "/admin", `{"action":"link"}`, nil); code != 404 {
		t.Fatalf("server control through the gateway: %d", code)
	}
	code, body = send("GET", "/api/processes?profile=app&view=current", "", map[string]string{"Authorization": "Bearer " + session.Token})
	if code != 200 || !strings.Contains(body, `"url":"https://api.p1.app.localhost:`+strconv.Itoa(f.gateway)+`"`) {
		t.Fatalf("processes page: %d %s", code, body)
	}
	var page struct {
		Instances []struct {
			ID string `json:"instance_id"`
		} `json:"instances"`
	}
	if json.Unmarshal([]byte(body), &page) != nil || len(page.Instances) != 1 {
		t.Fatalf("instances: %s", body)
	}
	if code, body := send("GET", "/api/project?profile=app&instance="+page.Instances[0].ID, "", map[string]string{"Authorization": "Bearer " + session.Token}); code != 200 || !strings.Contains(body, `"guidance":"docker compose -p p1 exec devtools dvt project up api"`) {
		t.Fatalf("project commands: %d %s", code, body)
	}
	if code, out := call("project", "status"); code != 0 || !strings.Contains(out, `"dashboard":"`+origin+`"`) {
		t.Fatalf("project status: %d %s", code, out)
	}

	// The container runs no host command, whichever way it is asked, and a
	// name is refused only when neither devtools.toml nor a record has it.
	if code, out := call("process", "start", "host"); code != 3 || !strings.Contains(out, `"host_command_in_docker_mode"`) {
		t.Fatalf("process start of a host command: %d %s", code, out)
	}
	start, _ := json.Marshal(map[string]any{"domain": "process", "profile": "app", "process": map[string]any{"action": "start", "directory": f.workspace, "command": "host", "request_id": "11111111-1111-4111-8111-111111111111"}})
	if code, body := send("POST", "/api/actions", string(start), map[string]string{"Authorization": "Bearer " + session.Token, "Origin": origin, "Content-Type": "application/json"}); code == 200 || !strings.Contains(body, `"host_command_in_docker_mode"`) {
		t.Fatalf("dashboard start of a host command: %d %s", code, body)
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
	refused := func(code int, out string) bool {
		return code == 3 && strings.Contains(out, `"host_invalid"`) && strings.Contains(out, `"dvt","instance","name","p1"`)
	}
	waitFor(t, serve, func() (int, string) { return call("docker", "serve", "check") }, refused)
	if code, out := call("dashboard"); !refused(code, out) {
		t.Fatalf("dashboard with an invalid alias: %d %s", code, out)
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
