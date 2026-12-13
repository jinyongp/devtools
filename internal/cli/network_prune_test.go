package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	proxyapi "github.com/jinyongp/devtools/internal/proxy"
	"github.com/jinyongp/devtools/internal/tasks"
)

// hosts remove works without the declared listener, and the command printed for
// a removed declaration clears exactly what it left behind.
func TestHostsRemoveWithoutListenerAndUndeclaredGuidance(t *testing.T) {
	app := testApp(t)
	profiles, _ := app.dataDirectory()
	data := filepath.Dir(profiles)
	manager := cliTestManager(data)
	app.proxyManager = func(string) proxyapi.Manager { return manager }
	path := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0600); err != nil {
		t.Fatal(err)
	}
	system := hosts.System{Path: path}
	write := func(ctx context.Context, _ string, input any, _ bool) *protocol.Error {
		return system.Apply(ctx, input.(hosts.Request))
	}
	app.configureHosts = func(m *hosts.Manager) { m.System, m.Run = system, write }

	root := privateTempDir(t)
	t.Chdir(root)
	config := "profile='app'\n[ports.web]\nport=45111\nstrict=true\n[proxies.app]\nhost='app.test'\nport='web'\nlistener='gone'\ndns='hosts'\n"
	if err := os.WriteFile("devtools.toml", []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, diagnostic := invoke(t, app, "", "port", "allocate", "web"); code != 0 {
		t.Fatal(diagnostic)
	}
	store := ports.Store{Directory: filepath.Join(data, "ports")}
	st, e := store.Read()
	if e != nil {
		t.Fatal(e)
	}
	ref := func(name string) network.RouteRef {
		return network.RouteRef{Scope: "project", Profile: "app", InstanceID: st.Instances[0].ID, Proxy: name}
	}
	seed := hosts.Manager{Data: data, System: system, Run: write}
	listener := tasks.ID()
	for _, name := range []string{"app", "former", "other"} {
		if _, e := seed.Change(context.Background(), ref(name).Key()+"/"+listener, []hosts.Mapping{{Host: name + ".test", Address: "127.0.0.1"}}, ""); e != nil {
			t.Fatal(e)
		}
	}
	if e := store.Update(context.Background(), func(st *ports.State) (bool, *protocol.Error) {
		digest := project.Digest("former")
		return true, st.SetActivation(network.Activation{Route: ref("former"), Mode: "active", Host: "former.test", Listener: "gone", DNS: "hosts", ConfigDigest: digest, SourceDigest: digest, NetworkDigest: digest})
	}); e != nil {
		t.Fatal(e)
	}
	hostsFile := func() string {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	// suggestion returns the single ready argv a failure offers.
	suggestion := func(args ...string) []string {
		t.Helper()
		code, out, diagnostic := invoke(t, app, "", args...)
		var response struct {
			Error struct {
				Code    string `json:"code"`
				Details struct {
					Remedies []protocol.Remedy `json:"remedies"`
				} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(out+diagnostic), &response); err != nil || code == 0 || response.Error.Code != "route_not_found" {
			t.Fatal("expected route_not_found", code, out, diagnostic, err)
		}
		remedies := response.Error.Details.Remedies
		if len(remedies) != 1 || remedies[0].State != "ready" {
			t.Fatal("expected one ready action", remedies)
		}
		return remedies[0].Argv
	}

	argv := suggestion("proxy", "hosts", "remove", "former", "--dir", root)
	if strings.Join(argv, " ") != "devtools proxy prune --route-ref "+ref("former").Key() {
		t.Fatal(argv)
	}
	if typo := suggestion("proxy", "hosts", "remove", "nothing"); strings.Join(typo, " ") != "devtools proxy prune" {
		t.Fatal(typo)
	}
	code, text, diagnostic := invoke(t, app, "", append([]string{"--format", "text"}, argv[1:]...)...)
	if code != 0 || !strings.Contains(text, "Not declared") || !strings.Contains(text, "former.test") || !strings.Contains(text, root) {
		t.Fatal("preview does not explain the selection", code, text, diagnostic)
	}
	t.Log(text)
	preview := outputData(t, app, argv[1:])
	apply := actionArgv(t, preview)
	result := outputData(t, app, apply[1:])
	if result["changed"] != true || strings.Contains(hostsFile(), "former.test") || !strings.Contains(hostsFile(), "other.test") || !strings.Contains(hostsFile(), "app.test") {
		t.Fatal("suggested prune did not remove only its records", result, hostsFile())
	}
	if st, e = store.Read(); e != nil || st.Activation(ref("former")) != nil {
		t.Fatal("orphaned activation kept", e)
	}
	if replay := outputData(t, app, apply[1:]); replay["replayed"] != true {
		t.Fatal("same request did not replay", replay)
	}

	// A record whose directory is gone is left in place with a command that
	// names it; that command removes it.
	gone := privateTempDir(t)
	if err := os.WriteFile(filepath.Join(gone, "devtools.toml"), []byte("profile='gone'\n[ports.web]\nport=45112\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Allocate from outside: Windows cannot remove a directory that was the
	// working directory while the handle is still held.
	if code, _, diagnostic := invoke(t, app, "", "port", "allocate", "web", "--dir", gone); code != 0 {
		t.Fatal(diagnostic)
	}
	if st, e = store.Read(); e != nil {
		t.Fatal(e)
	}
	lost := network.RouteRef{Scope: "project", Profile: "gone", Proxy: "lost"}
	for _, instance := range st.Instances {
		if instance.Profile == "gone" {
			lost.InstanceID = instance.ID
		}
	}
	if e := store.Update(context.Background(), func(st *ports.State) (bool, *protocol.Error) {
		return true, st.SetActivation(network.Activation{Route: lost, Mode: "disabled"})
	}); e != nil {
		t.Fatal(e)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	left := outputData(t, app, []string{"proxy", "prune", "--route-ref", "global/" + tasks.ID()})
	if actions, _ := left["next_actions"].([]any); len(actions) != 0 {
		t.Fatal("empty selection offered an apply", left)
	}
	code, text, diagnostic = invoke(t, app, "", "--format", "text", "proxy", "prune")
	if code != 0 || !strings.Contains(text, "Left in place") || !strings.Contains(text, "Directory not found") || !strings.Contains(text, "--route-ref "+lost.Key()) {
		t.Fatal("unconfirmed record is not explained", code, text, diagnostic)
	}
	item := outputData(t, app, []string{"proxy", "prune"})["item"].(map[string]any)
	excluded := item["excluded"].([]any)
	if len(excluded) != 1 {
		t.Fatal(excluded)
	}
	remedies, _ := excluded[0].(map[string]any)["remedies"].([]any)
	if len(remedies) != 2 || !strings.Contains(fmt.Sprint(remedies[0]), "instance move id:"+lost.InstanceID) {
		t.Fatal("a moved checkout is not offered before removal", remedies)
	}
	named := actionArgv(t, map[string]any{"next_actions": remedies[1:]})
	apply = actionArgv(t, outputData(t, app, named[1:]))
	outputData(t, app, apply[1:])
	if st, e = store.Read(); e != nil || st.Activation(lost) != nil {
		t.Fatal("named record kept", e)
	}

	removed := outputData(t, app, []string{"proxy", "hosts", "remove", "app"})
	if removed["changed"] != true || strings.Contains(hostsFile(), "app.test") || !strings.Contains(hostsFile(), "other.test") {
		t.Fatal("removal without its listener failed", removed, hostsFile())
	}
}

func actionArgv(t *testing.T, data map[string]any) []string {
	t.Helper()
	actions, _ := data["next_actions"].([]any)
	if len(actions) != 1 {
		t.Fatal("preview offers no apply action", data)
	}
	action, _ := actions[0].(map[string]any)
	values, _ := action["argv"].([]any)
	argv := []string{}
	for _, value := range values {
		argv = append(argv, value.(string))
	}
	if action["state"] != "ready" || len(argv) == 0 {
		t.Fatal("apply action is not ready", action)
	}
	return argv
}
