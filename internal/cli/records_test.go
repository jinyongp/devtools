package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jinyongp/devtools/internal/hosts"
	"github.com/jinyongp/devtools/internal/netops"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/paths"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	proxyapi "github.com/jinyongp/devtools/internal/proxy"
	"github.com/jinyongp/devtools/internal/tasks"
)

type recordsFixture struct {
	t     *testing.T
	app   *App
	data  string
	path  string
	store ports.Store
	seed  hosts.Manager
}

func newRecordsFixture(t *testing.T) *recordsFixture {
	t.Helper()
	app := testApp(t)
	profiles, _ := app.dataDirectory()
	f := &recordsFixture{t: t, app: app, data: filepath.Dir(profiles), path: filepath.Join(t.TempDir(), "hosts")}
	manager := cliTestManager(f.data)
	// The in-process daemon holds its lease in the data directory, which Windows
	// cannot remove until it has stopped.
	serving, stop := context.WithCancel(context.Background())
	var daemons sync.WaitGroup
	t.Cleanup(func() {
		stop()
		daemons.Wait()
	})
	manager.Spawn = func(_ string, attemptID string) error {
		daemons.Go(func() { _ = manager.Serve(serving, attemptID) })
		return nil
	}
	app.proxyManager = func(string) proxyapi.Manager { return manager }
	// Cleanup and diagnostics must not read the user's own directories.
	own := privateTempDir(t)
	app.userPaths = func() (paths.Directories, error) {
		return paths.Directories{Config: filepath.Join(own, "config"), Data: f.data, Cache: filepath.Join(own, "cache")}, nil
	}
	if err := os.WriteFile(f.path, []byte("127.0.0.1 localhost\n"), 0600); err != nil {
		t.Fatal(err)
	}
	system := hosts.System{Path: f.path}
	write := func(ctx context.Context, _ string, input any, _ bool) *protocol.Error {
		return system.Apply(ctx, input.(hosts.Request))
	}
	app.configureHosts = func(m *hosts.Manager) { m.System, m.Run = system, write }
	f.seed = hosts.Manager{Data: f.data, System: system, Run: write}
	f.store = ports.Store{Directory: filepath.Join(f.data, "ports")}
	if _, e := f.store.ConfigureListener(context.Background(), "default", "127.0.0.1:45199", "", false); e != nil {
		t.Fatal(e)
	}
	return f
}

// checkout declares a project and allocates its port.
func (f *recordsFixture) checkout(profile string, port int, proxies string) (string, string) {
	f.t.Helper()
	dir := privateTempDir(f.t)
	f.declare(dir, profile, port, proxies)
	f.run("port", "allocate", "web", "--dir", dir)
	p, e := project.Resolve(dir, "")
	if e != nil {
		f.t.Fatal(e)
	}
	return p.Root, f.state().Find(profile, "", p.Root).ID
}

func (f *recordsFixture) declare(dir, profile string, port int, proxies string) {
	f.t.Helper()
	config := fmt.Sprintf("profile=%q\n[ports.web]\nport=%d\n%s", profile, port, proxies)
	if err := os.WriteFile(filepath.Join(dir, project.Filename), []byte(config), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *recordsFixture) state() *ports.State {
	f.t.Helper()
	st, e := f.store.Read()
	if e != nil {
		f.t.Fatal(e)
	}
	return st
}

// abandon stores what a removed declaration leaves: a mapping and an active record.
func (f *recordsFixture) abandon(profile, instance, name string) network.RouteRef {
	f.t.Helper()
	ref := network.RouteRef{Scope: "project", Profile: profile, InstanceID: instance, Proxy: name}
	listener := f.state().Listener("default").ID
	if _, e := f.seed.Change(context.Background(), ref.Key()+"/"+listener, []hosts.Mapping{{Host: name + ".test", Address: "127.0.0.1"}}, ""); e != nil {
		f.t.Fatal(e)
	}
	if e := f.store.Update(context.Background(), func(st *ports.State) (bool, *protocol.Error) {
		digest := project.Digest(name)
		st.UpgradeNetwork()
		return true, st.SetActivation(network.Activation{Route: ref, Mode: "active", Host: name + ".test", Listener: "default", DNS: "hosts", ConfigDigest: digest, SourceDigest: digest, NetworkDigest: digest})
	}); e != nil {
		f.t.Fatal(e)
	}
	return ref
}

func (f *recordsFixture) run(args ...string) map[string]any {
	f.t.Helper()
	return outputData(f.t, f.app, args)
}

func (f *recordsFixture) text(args ...string) string {
	f.t.Helper()
	code, out, diagnostic := invoke(f.t, f.app, "", append([]string{"--format", "text"}, args...)...)
	if code != 0 {
		f.t.Fatal(args, out, diagnostic)
	}
	return out
}

// A removal journaled by v0.54.1 replays, although removal no longer records
// the listener and mappings.
func TestHostsRemoveReplaysAnEarlierRequest(t *testing.T) {
	f := newRecordsFixture(t)
	dir, instance := f.checkout("app", 45152, "[proxies.app]\nhost='app.test'\nport='web'\ndns='hosts'\n")
	ref := network.RouteRef{Scope: "project", Profile: "app", InstanceID: instance, Proxy: "app"}
	listener := f.state().Listener("default")
	mappings, e := proxyapi.DNSMapping("app.test", "hosts", *listener)
	if e != nil {
		t.Fatal(e)
	}
	id := tasks.ID()
	if _, e := (netops.Store{Data: f.data}).Apply(context.Background(), id, struct {
		Action, Owner, Digest string
		Mappings              any
	}{"remove", ref.Key() + "/" + listener.ID, "", mappings}, nil, func(*netops.Journal) (any, *protocol.Error) {
		return map[string]any{"route_ref": ref, "changed": true, "os_write": true}, nil
	}); e != nil {
		t.Fatal(e)
	}
	result := f.run("proxy", "hosts", "remove", "app", "--dir", dir, "--request-id", id)
	if result["replayed"] != true || result["changed"] != true {
		t.Fatal(result)
	}
}

// commands returns the argv of every ready action in a result field.
func commands(t *testing.T, actions any) []string {
	t.Helper()
	body, err := json.Marshal(actions)
	if err != nil {
		t.Fatal(err)
	}
	var remedies []protocol.Remedy
	if actions != nil {
		if err := json.Unmarshal(body, &remedies); err != nil {
			t.Fatal(err)
		}
	}
	out := []string{}
	for _, remedy := range remedies {
		if remedy.State == "ready" {
			out = append(out, strings.Join(remedy.Argv, " "))
		}
	}
	return out
}

// prune runs the suggested command and the apply its preview offers.
func (f *recordsFixture) prune(command string) {
	f.t.Helper()
	if !strings.HasPrefix(command, "devtools proxy prune") {
		f.t.Fatal(command)
	}
	preview := f.run(strings.Fields(command)[1:]...)
	f.run(actionArgv(f.t, preview)[1:]...)
}

func (f *recordsFixture) bytes() string {
	f.t.Helper()
	var out strings.Builder
	for _, path := range []string{f.path, filepath.Join(f.data, "ports", "registry.json"), filepath.Join(f.data, "hosts", "references.json")} {
		body, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			f.t.Fatal(err)
		}
		out.Write(body)
	}
	return out.String()
}

func doctorCheck(data map[string]any, id string) map[string]any {
	checks, _ := data["checks"].([]any)
	for _, value := range checks {
		if check, _ := value.(map[string]any); check["id"] == id {
			return check
		}
	}
	return nil
}

// Every screen reports orphaned records as one line and one command, running
// that command clears the report, and queries change nothing.
func TestOrphanedRecordsAreReportedUntilTheSuggestedPrune(t *testing.T) {
	f := newRecordsFixture(t)
	root, instance := f.checkout("app", 45121, "")
	other, _ := f.checkout("other", 45122, "")
	t.Chdir(root)

	screens := [][]string{{"proxy", "hosts", "status"}, {"diagnostics"}, {"doctor"}, {"cleanup", "preview"}}
	clean := func() {
		t.Helper()
		for _, args := range screens {
			if out := f.text(args...); strings.Contains(out, "proxy prune") || strings.Contains(out, "orphaned") {
				t.Fatal("reported without orphans", args, out)
			}
		}
		if data := f.run("proxy", "hosts", "status"); data["orphaned_records"] != nil || len(commands(t, data["next_actions"])) != 0 {
			t.Fatal(data)
		}
		if data := f.run("diagnostics")["network"].(map[string]any); data["orphaned_records"] != nil {
			t.Fatal(data)
		}
		if data := f.run("doctor"); doctorCheck(data, "proxy_records") != nil {
			t.Fatal(data)
		}
		if data := f.run("cleanup", "preview"); data["next_actions"] != nil {
			t.Fatal(data)
		}
	}
	clean()

	f.abandon("app", instance, "former")
	before := f.bytes()
	const command = "devtools proxy prune"
	const line = "1 hosts entry and 1 activation record from removed routes"
	for _, args := range screens {
		out := f.text(args...)
		if flat := strings.Join(strings.Fields(out), " "); strings.Count(out, command) != 1 || strings.Count(flat, line) != 1 {
			t.Fatal("expected one line and one command", args, out)
		}
		t.Log(out)
	}
	status := f.run("proxy", "hosts", "status")
	owners := status["owners"].([]any)
	if len(owners) != 1 || owners[0].(map[string]any)["classification"] != "route_undeclared" || !slices.Equal(commands(t, status["next_actions"]), []string{command}) {
		t.Fatal(status)
	}
	report := f.run("diagnostics")["network"].(map[string]any)
	if fmt.Sprint(report["orphaned_records"].(map[string]any)["hosts_owners"]) != "1" {
		t.Fatal(report)
	}
	diagnosis := f.run("doctor", "--check")
	if check := doctorCheck(diagnosis, "proxy_records"); diagnosis["ready"] != true || check == nil || check["required"] != false {
		t.Fatal("advisory check changed readiness", diagnosis)
	}
	if elsewhere := f.run("doctor", "--dir", other); doctorCheck(elsewhere, "proxy_records") != nil {
		t.Fatal("another project's records reported", elsewhere)
	}
	if preview := f.run("cleanup", "preview", "--profile", "other"); preview["next_actions"] != nil {
		t.Fatal(preview)
	}
	if f.bytes() != before {
		t.Fatal("a query changed stored state")
	}

	f.prune(commands(t, status["next_actions"])[0])
	clean()
	if strings.Contains(f.bytes(), "former.test") {
		t.Fatal("records remain", f.bytes())
	}
}

// Instance commands keep the network records and say how to remove them.
func TestInstanceCommandsReportRemainingRecords(t *testing.T) {
	for _, command := range []string{"port prune", "instance remove", "cleanup apply"} {
		t.Run(command, func(t *testing.T) {
			f := newRecordsFixture(t)
			dir, instance := f.checkout("app", 45131, "")
			ref := f.abandon("app", instance, "former")
			if command == "instance remove" {
				f.run("port", "release", "web", "--dir", dir)
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}

			// A missing directory may be a moved checkout: move comes first.
			list := f.run("proxy", "list", "--profile", "app")
			actions := list["next_actions"].([]any)
			if len(actions) != 2 || !strings.Contains(fmt.Sprint(actions[0]), "instance move id:"+instance) || !slices.Equal(commands(t, actions[1:]), []string{"devtools proxy prune --route-ref " + ref.Key()}) {
				t.Fatal(list)
			}
			if network := f.run("diagnostics")["network"].(map[string]any); network["orphaned_records"] != nil || !strings.Contains(fmt.Sprint(network["remedies"]), "instance move") {
				t.Fatal("unconfirmed records called orphans", network)
			}
			for _, args := range [][]string{{"diagnostics"}, {"proxy", "list", "--profile", "app"}} {
				out := f.text(args...)
				move, prune := strings.Index(out, "instance move id:"+instance), strings.Index(out, "--route-ref")
				if move < 0 || prune < move {
					t.Fatal("instance move is not offered first", args, out)
				}
				t.Log(out)
			}

			var result map[string]any
			switch command {
			case "port prune":
				result = f.run("port", "prune", "--profile", "app")
			case "instance remove":
				result = f.run("instance", "remove", "id:"+instance, "--profile", "app")
			case "cleanup apply":
				plan := f.run("cleanup", "preview")
				if !strings.Contains(fmt.Sprint(plan["next_actions"]), "instance move id:"+instance) {
					t.Fatal(plan)
				}
				candidate := ""
				for _, value := range plan["items"].([]any) {
					if item := value.(map[string]any); item["kind"] == "missing_instance" {
						candidate = item["id"].(string)
					}
				}
				result = f.run("cleanup", "apply", plan["id"].(string), "--item", candidate, "--request-id", tasks.ID())
			}
			count, _ := result["network_records"].(map[string]any)
			if fmt.Sprint(count["hosts_owners"], count["activations"]) != "1 1" || !slices.Equal(commands(t, result["next_actions"]), []string{"devtools proxy prune"}) {
				t.Fatal(result)
			}
			f.prune(commands(t, result["next_actions"])[0])
			if f.state().Activation(ref) != nil || strings.Contains(f.bytes(), "former.test") {
				t.Fatal("records remain", f.bytes())
			}
		})
	}
}

// The first suggestion for a missing directory keeps a moved checkout's records.
func TestMovedCheckoutKeepsItsRecords(t *testing.T) {
	f := newRecordsFixture(t)
	dir, instance := f.checkout("app", 45141, "[proxies.former]\nhost='former.test'\nport='web'\ndns='hosts'\n")
	f.abandon("app", instance, "former")
	moved := filepath.Join(privateTempDir(t), "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	list := f.run("proxy", "list", "--profile", "app")
	if !strings.Contains(fmt.Sprint(list["next_actions"]), "instance move id:"+instance+" --profile app --dir") {
		t.Fatal(list)
	}
	f.run("instance", "move", "id:"+instance, "--profile", "app", "--dir", moved)
	list = f.run("proxy", "list", "--profile", "app")
	if strings.Contains(fmt.Sprint(list), "location_missing") || strings.Contains(fmt.Sprint(list["next_actions"]), "proxy prune") {
		t.Fatal(list)
	}
}

// A changed declaration is named until the suggested proxy up applies it.
func TestProxyListReportsActivationDrift(t *testing.T) {
	f := newRecordsFixture(t)
	const declared = "[proxies.app]\nhost='app.localhost'\nport='web'\n"
	dir, _ := f.checkout("app", 45151, declared)
	t.Chdir(dir)
	f.run("proxy", "up", "app", "--request-id", tasks.ID())
	if list := f.text("proxy", "list"); strings.Contains(list, "since proxy up") {
		t.Fatal(list)
	}
	f.declare(dir, "app", 45151, "[proxies.app]\nhost='renamed.localhost'\nport='web'\n")
	list := f.run("proxy", "list")
	row := list["items"].([]any)[0].(map[string]any)
	if fmt.Sprint(row["activation_drift"]) != "[host]" || row["status"] != "ready" {
		t.Fatal(row)
	}
	out := f.text("proxy", "list")
	if strings.Count(out, "since proxy up (host)") != 1 {
		t.Fatal(out)
	}
	t.Log(out)
	actions := commands(t, list["next_actions"])
	if len(actions) != 1 {
		t.Fatal(list)
	}
	f.run(strings.Fields(actions[0])[1:]...)
	list = f.run("proxy", "list")
	if row = list["items"].([]any)[0].(map[string]any); row["activation_drift"] != nil || len(commands(t, list["next_actions"])) != 0 {
		t.Fatal("drift not cleared", list)
	}
	status := f.run("proxy", "status")["item"].(map[string]any)
	if status["unused"] != nil {
		t.Fatal("used listener marked", status)
	}
	f.run("proxy", "configure", "--listener", "spare", "--http-address", "127.0.0.1:45153", "--request-id", tasks.ID())
	if out := f.text("proxy", "status", "--all"); !strings.Contains(out, "Not used by any route or exposure: spare.") {
		t.Fatal(out)
	}
	if f.state().Listener("spare") == nil {
		t.Fatal("unused listener removed")
	}
}
