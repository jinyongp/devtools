package composeadapter

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/dockerspec"
	"github.com/jinyongp/devtools/internal/project"
)

// model mirrors `docker compose --profile managed config --format json`
// from Compose v5.1.3 for a project read at /workspace: `$$` stays escaped,
// secret modes are octal strings, unset fields are null.
const model = `{
  "name": "shop",
  "networks": {"default": {"name": "shop_default", "ipam": {}}},
  "secrets": {
    "token": {"name": "shop_token", "environment": "TOKEN_SRC"},
    "keyfile": {"name": "shop_keyfile", "file": "/workspace/key.pem"}
  },
  "volumes": {
    "data": {"name": "shop_data"},
    "state": {"name": "shop_state"},
    "outside": {"name": "outside", "external": true},
    "hostdir": {"name": "shop_hostdir", "driver_opts": {"type": "none", "o": "bind", "device": "/srv"}}
  },
  "services": {
    "devtools": {
      "command": null, "entrypoint": null, "image": "ghcr.io/jinyongp/devtools:1",
      "networks": {"default": null},
      "volumes": [{"type": "volume", "source": "state", "target": "/var/lib/devtools", "volume": {}},
                  {"type": "bind", "source": "/workspace", "target": "/workspace", "read_only": true, "bind": {}}]
    },
    "api": {
      "profiles": ["managed"],
      "develop": {"watch": [{"path": "/workspace/app", "action": "sync+restart", "target": "/app", "exec": {"command": null}, "ignore": ["node_modules"]}]},
      "command": ["sh", "-c", "echo $$HOME"],
      "depends_on": {"db": {"condition": "service_healthy", "required": true}},
      "entrypoint": null,
      "environment": {"A": "1", "PRICE": "$$5", "UNSET": null},
      "healthcheck": {"test": ["CMD", "true"], "interval": "5s", "retries": 3},
      "image": "busybox:1.2",
      "networks": {"default": {"aliases": ["api-alias"]}},
      "secrets": [{"source": "token", "target": "/run/secrets/token", "uid": "1000", "mode": "0400"}],
      "volumes": [{"type": "volume", "source": "data", "target": "/data", "volume": {}},
                  {"type": "tmpfs", "target": "/tmp/cache"}],
      "working_dir": "/app"
    },
    "db": {
      "profiles": ["managed"], "command": null, "entrypoint": null,
      "healthcheck": {"test": ["CMD-SHELL", "pg_isready"]},
      "build": {"context": "/workspace/db", "dockerfile": "Dockerfile"}, "pull_policy": "build",
      "networks": {"default": null}
    }
  }
}`

func shopContext(services map[string]string) project.Context {
	commands := map[string]project.Command{}
	for command, service := range services {
		commands[command] = project.Command{Compose: &project.ComposeService{Service: service}}
	}
	return project.Context{Commands: commands, Compose: &project.ComposeSettings{SecretEnv: map[string]string{"TOKEN_SRC": "API_TOKEN"}}}
}

func parse(t *testing.T, data string) *Model {
	t.Helper()
	m, err := Parse([]byte(data), "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSpecTranslatesManagedService(t *testing.T) {
	m := parse(t, model)
	p := shopContext(map[string]string{"api": "api", "db": "db"})
	api := p.Commands["api"]
	api.Env, api.Bundle, api.Exec = "dev", "web", []string{"node", "server.js"}
	api.Bind = map[string]project.Binding{"PUBLIC_URL": {Proxy: "api"}}
	p.Commands["api"] = api
	if rejections := m.Check(p); len(rejections) != 0 {
		t.Fatal(rejections)
	}
	spec, rejections := m.Spec(p, "api", dockerspec.KindService)
	if len(rejections) != 0 {
		t.Fatal(rejections)
	}
	if spec.Project != "shop" || spec.Service != "api" || spec.Command != "api" || spec.Kind != dockerspec.KindService {
		t.Fatalf("identity %+v", spec)
	}
	if spec.Image.Ref != "busybox:1.2" || spec.Image.Build || spec.WorkingDir != "/app" {
		t.Fatalf("image/workdir %+v", spec.Image)
	}
	// devtools.toml exec replaces the Compose command; the entrypoint is kept.
	if !reflect.DeepEqual(spec.Cmd, []string{"node", "server.js"}) || spec.Entrypoint != nil {
		t.Fatalf("command %q entrypoint %q", spec.Cmd, spec.Entrypoint)
	}
	if !reflect.DeepEqual(spec.Env, map[string]string{"A": "1", "PRICE": "$5"}) {
		t.Fatalf("env %v", spec.Env)
	}
	if spec.Values.Env != "dev" || spec.Values.Bundle != "web" || spec.Values.Bind["PUBLIC_URL"].Proxy != "api" {
		t.Fatalf("values %+v", spec.Values)
	}
	if spec.Ready == nil || !reflect.DeepEqual(spec.Ready.Test, []string{"CMD", "true"}) || spec.Ready.Retries != 3 || spec.Ready.Interval != "5s" {
		t.Fatalf("ready %+v", spec.Ready)
	}
	if !reflect.DeepEqual(spec.Networks, []dockerspec.Network{{Name: "shop_default", Aliases: []string{"api-alias"}}}) {
		t.Fatalf("networks %+v", spec.Networks)
	}
	if !reflect.DeepEqual(spec.Volumes, []dockerspec.Volume{{Type: "volume", Name: "data", Target: "/data"}, {Type: "tmpfs", Target: "/tmp/cache"}}) {
		t.Fatalf("volumes %+v", spec.Volumes)
	}
	if !reflect.DeepEqual(spec.Secrets, []dockerspec.Secret{{Name: "token", Vault: "API_TOKEN", Target: "/run/secrets/token", UID: "1000", Mode: 0o400}}) {
		t.Fatalf("secrets %+v", spec.Secrets)
	}
	if !reflect.DeepEqual(spec.Sync, []dockerspec.Sync{{Path: "app", Target: "/app", Action: "sync+restart", Ignore: []string{"node_modules"}}}) {
		t.Fatalf("sync %+v", spec.Sync)
	}
	if !reflect.DeepEqual(spec.DependsOn, []dockerspec.Dependency{{Service: "db", Condition: "service_healthy"}}) {
		t.Fatalf("depends_on %+v", spec.DependsOn)
	}
	if len(spec.Labels) != 5 || spec.Labels[dockerspec.LabelProject] != "shop" || spec.Labels[dockerspec.LabelService] != "api" || spec.Labels[dockerspec.LabelOneoff] != "False" || spec.Labels[dockerspec.LabelContainerNumber] != "1" || len(spec.Labels[dockerspec.LabelConfigHash]) != 64 {
		t.Fatalf("labels %v", spec.Labels)
	}
	// The directory is recorded as resolved on this host (a drive is added on Windows).
	if spec.Provenance.ProjectDirectory != realPath("/workspace") || !strings.HasPrefix(spec.Provenance.ModelHash, "sha256:") {
		t.Fatalf("provenance %+v", spec.Provenance)
	}
	// The command line still holds a literal `$` for the shell to expand.
	if spec.Cmd[0] != "node" {
		t.Fatal(spec.Cmd)
	}
	db, rejections := m.Spec(p, "db", dockerspec.KindJob)
	if len(rejections) != 0 || db.Image.Ref != "shop-db" || !db.Image.Build || db.Kind != dockerspec.KindJob {
		t.Fatalf("built image %+v %v", db.Image, rejections)
	}
	// Same service input, same config hash; the hash follows the service.
	again, _ := m.Spec(p, "api", dockerspec.KindService)
	if again.Labels[dockerspec.LabelConfigHash] != spec.Labels[dockerspec.LabelConfigHash] || db.Labels[dockerspec.LabelConfigHash] == spec.Labels[dockerspec.LabelConfigHash] {
		t.Fatal("config hash is not per service and stable")
	}
}

func TestSelectPrefersRequestedCommand(t *testing.T) {
	p := shopContext(map[string]string{"api": "api", "migrate": "tools", "test": "tools"})
	for _, name := range []string{"migrate", "test"} {
		targets, err := Select(p, []string{name, "api"})
		if err != nil || targets["tools"] != name || targets["api"] != "api" {
			t.Fatalf("%s: %v %v", name, targets, err)
		}
	}
	if _, err := Select(p, []string{"migrate", "migrate"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Select(p, []string{"migrate", "test"}); err == nil || !strings.Contains(err.Error(), "migrate and test both use Compose service tools") {
		t.Fatal(err)
	}
}

func TestDependencyStartsTheServiceItself(t *testing.T) {
	p := shopContext(map[string]string{"backup": "db", "db": "db", "check": "cache", "store": "cache"})
	for _, name := range []string{"backup", "check"} {
		c := p.Commands[name]
		c.Exec = []string{"sh", "-c", "true"}
		p.Commands[name] = c
	}
	if targets, err := Select(p, []string{"api"}); err != nil || targets["db"] != "db" || targets["cache"] != "store" {
		t.Fatalf("%v %v", targets, err)
	}
}

func TestComposeCommandUnescapesDollar(t *testing.T) {
	m := parse(t, model)
	p := shopContext(map[string]string{"api": "api", "db": "db"})
	spec, rejections := m.Spec(p, "api", dockerspec.KindService)
	if len(rejections) != 0 || !reflect.DeepEqual(spec.Cmd, []string{"sh", "-c", "echo $HOME"}) {
		t.Fatalf("%q %v", spec.Cmd, rejections)
	}
}

func TestExecReferencesStayInTheContainer(t *testing.T) {
	m := parse(t, model)
	p := shopContext(map[string]string{"api": "api", "db": "db"})
	c := p.Commands["api"]
	c.Exec = []string{"sh", "-c", "echo $${PUBLIC_URL}"}
	p.Commands["api"] = c
	if spec, rejections := m.Spec(p, "api", dockerspec.KindService); len(rejections) != 0 || spec.Cmd[2] != "echo ${PUBLIC_URL}" {
		t.Fatalf("%q %v", spec.Cmd, rejections)
	}
	c.Exec = []string{"echo", "${bind.PUBLIC_URL}"}
	p.Commands["api"] = c
	if _, rejections := m.Spec(p, "api", dockerspec.KindService); len(rejections) != 1 || rejections[0].Field != "exec" || !strings.Contains(rejections[0].Reason, "commands.api cannot use ${...}") {
		t.Fatalf("%v", rejections)
	}
}

// edit applies a change to the api service of the fixture.
func edit(t *testing.T, change func(services map[string]map[string]any, top map[string]any)) *Model {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(model), &doc); err != nil {
		t.Fatal(err)
	}
	services := map[string]map[string]any{}
	for name, value := range doc["services"].(map[string]any) {
		services[name] = value.(map[string]any)
	}
	change(services, doc)
	doc["services"] = services
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return parse(t, string(data))
}

// What the Compose file takes out of the image stays taken out, and the
// project's bundle applies to a command without its own.
func TestSpecKeepsRemovedImageSettings(t *testing.T) {
	m := edit(t, func(s map[string]map[string]any, _ map[string]any) {
		s["api"]["entrypoint"] = []any{}
		s["api"]["healthcheck"] = map[string]any{"disable": true}
	})
	p := shopContext(map[string]string{"api": "api", "db": "db"})
	p.Bundle = "shared"
	spec, rejections := m.Spec(p, "api", dockerspec.KindService)
	if len(rejections) != 0 {
		t.Fatal(rejections)
	}
	if spec.Entrypoint == nil || len(spec.Entrypoint) != 0 || !reflect.DeepEqual(spec.UnsetEnv, []string{"UNSET"}) || spec.Ready == nil || !reflect.DeepEqual(spec.Ready.Test, []string{"NONE"}) || spec.Healthy() || spec.Values.Bundle != "shared" {
		t.Fatalf("%+v", spec)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var read dockerspec.Spec
	if err := json.Unmarshal(data, &read); err != nil || read.Entrypoint == nil {
		t.Fatalf("the record drops the empty entrypoint: %v %s", err, data)
	}
}

// Compose never creates an external network, so no Compose service has to be
// on it, but the gateway must still reach what it serves.
func TestExternalNetworks(t *testing.T) {
	on := func(networks ...string) (dockerspec.Spec, []dockerspec.Rejection) {
		m := edit(t, func(s map[string]map[string]any, top map[string]any) {
			top["networks"].(map[string]any)["team"] = map[string]any{"name": "team-net", "external": true}
			joined := map[string]any{}
			for _, name := range networks {
				joined[name] = map[string]any{"aliases": []any{"shop-api"}}
			}
			s["api"]["networks"] = joined
		})
		p := shopContext(map[string]string{"api": "api", "db": "db"})
		p.DockerProxies = map[string]project.Proxy{"shop": {Compose: &project.ComposeEndpoint{Service: "api", Port: 80}}}
		if out := m.Check(p); len(out) > 0 {
			return dockerspec.Spec{}, out
		}
		return m.Spec(p, "api", dockerspec.KindService)
	}
	spec, out := on("default", "team")
	want := []dockerspec.Network{{Name: "shop_default", Aliases: []string{"shop-api"}}, {Name: "team-net", Aliases: []string{"shop-api"}, External: true}}
	if len(out) > 0 || !reflect.DeepEqual(spec.Networks, want) {
		t.Fatalf("%+v %v", spec.Networks, out)
	}
	if _, out := on("team"); len(out) != 1 || !strings.Contains(out[0].Error(), "networks share none with devtools, so proxies.shop cannot reach it") {
		t.Fatalf("unreachable proxy: %v", out)
	}
}

func bind(source string, readOnly bool) map[string]any {
	return map[string]any{"type": "bind", "source": source, "target": "/data", "read_only": readOnly, "bind": map[string]any{}}
}

// A bound folder is recorded by where it really is in the project, and one
// a link leads out of the project is refused.
func TestBindsStayInTheProject(t *testing.T) {
	root := realPath(t.TempDir())
	outside := t.TempDir()
	for _, dir := range []string{"data/pg", "conf"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"in": "data", "out": outside, "data/up": "../../"} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Skip("no symbolic links here:", err)
		}
	}
	check := func(volumes ...any) ([]dockerspec.Volume, []dockerspec.Rejection) {
		t.Helper()
		m := edit(t, func(s map[string]map[string]any, _ map[string]any) {
			delete(s["api"], "develop")
			s["api"]["volumes"] = volumes
		})
		m.Directory = root
		p := shopContext(map[string]string{"api": "api", "db": "db"})
		if out := m.Check(p); len(out) > 0 {
			return nil, out
		}
		spec, out := m.Spec(p, "api", dockerspec.KindService)
		return spec.Volumes, out
	}
	fixed := bind(filepath.Join(root, "conf"), true)
	fixed["target"], fixed["bind"], fixed["consistency"] = "/conf", map[string]any{"create_host_path": false}, "cached"
	all := bind(root, true)
	all["target"] = "/all"
	got, rejections := check(bind(filepath.Join(root, "in", "pg"), false), fixed, all)
	want := []dockerspec.Volume{
		{Type: "bind", Path: "data/pg", Create: true, Target: "/data"},
		{Type: "bind", Path: "conf", Target: "/conf", ReadOnly: true},
		{Type: "bind", Path: ".", Create: true, Target: "/all", ReadOnly: true},
	}
	if len(rejections) > 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, rejections)
	}
	for _, source := range []string{"out", "out/new", "data/up"} {
		if _, rejections := check(bind(filepath.Join(root, source), true)); len(rejections) != 1 || !strings.Contains(rejections[0].Error(), "not inside the project directory") {
			t.Errorf("%s: %v", source, rejections)
		}
	}
}

func TestCheckRejectsBeforeEffects(t *testing.T) {
	cases := []struct {
		name, want string
		targets    map[string]string
		change     func(map[string]map[string]any, map[string]any)
	}{
		{"host mount", `"api": volumes[0] mounts /srv, which is not inside the project directory`, nil, func(s map[string]map[string]any, _ map[string]any) {
			// Compose v5.1.3 emits an empty bind object for every bind mount.
			s["api"]["volumes"] = []any{bind("/srv", false)}
		}},
		{"checkout writable", `"api": volumes[0] mounts . writable, which would let the container change what devtools, Compose or Git run on the host`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["volumes"] = []any{bind("/workspace", false)}
		}},
		{"hooks writable", `"api": volumes[0] mounts ./.git/hooks writable`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["volumes"] = []any{bind("/workspace/.git/hooks", false)}
		}},
		{"Compose file writable", `"api": volumes[0] mounts ./Compose.yaml writable`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["volumes"] = []any{bind("/workspace/Compose.yaml", false)}
		}},
		{"Windows short name", `"api": volumes[0] mounts ./GIT~1/hooks writable`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["volumes"] = []any{bind("/workspace/GIT~1/hooks", false)}
		}},
		{"bind options", `"api": volumes[0] bind options other than create_host_path are not supported`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["volumes"] = []any{map[string]any{"type": "bind", "source": "/workspace/x", "target": "/data", "bind": map[string]any{"selinux": "z"}}}
		}},
		{"replaceable mount", `"db": volumes[0] mounts ./files/sub inside ./files, which api mounts writable`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["volumes"] = []any{bind("/workspace/files", false)}
			s["db"]["volumes"] = []any{bind("/workspace/files/sub", true)}
		}},
		{"published port", `"api": ports is not supported for managed services; publish through proxies.NAME.compose`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["ports"] = []any{map[string]any{"target": 80, "published": "8080"}}
		}},
		{"privileged", `"api": privileged is not supported for managed services`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["privileged"] = true
		}},
		{"added privilege", `"api": cap_add SYS_ADMIN goes beyond what the engine gives a container by default`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["cap_add"] = []any{"CAP_CHOWN", "SYS_ADMIN"}
		}},
		{"every privilege", `"api": cap_add ALL goes beyond`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["cap_add"] = []any{"ALL"}
		}},
		{"security profile", `"api": security_opt "seccomp=unconfined" is not supported; managed services take only no-new-privileges`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["security_opt"] = []any{"no-new-privileges:true", "seccomp=unconfined"}
		}},
		{"unreadable logs", `"api": logging driver "syslog" is not supported; Devtools reads the logs back`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["logging"] = map[string]any{"driver": "syslog"}
		}},
		{"swarm settings", `"api": uses an option Devtools cannot map: unknown field "replicas"`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["deploy"] = map[string]any{"replicas": 2, "placement": map[string]any{}}
		}},
		{"too few processes", `"api": pids_limit 8 is too low to receive profile values; allow at least 16`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["pids_limit"] = 8
		}},
		{"tmpfs over secrets", `"api": tmpfs target /run/secrets is where Docker mode mounts /run/secrets`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["tmpfs"] = []any{"/run/secrets"}
		}},
		{"tmpfs over a volume", `mounts /data twice`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["tmpfs"] = []any{"/data"}
		}},
		{"rebuild", `"api": develop.watch[0] action rebuild recreates the container outside Devtools`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["develop"] = map[string]any{"watch": []any{map[string]any{"path": "/workspace/app", "action": "rebuild"}}}
		}},
		{"watch outside", `"api": develop.watch[0] path /elsewhere is outside the project directory`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["develop"] = map[string]any{"watch": []any{map[string]any{"path": "/elsewhere", "action": "sync", "target": "/app"}}}
		}},
		{"missing profile", `"api": profiles must include "managed"`, nil, func(s map[string]map[string]any, _ map[string]any) {
			delete(s["api"], "profiles")
		}},
		{"unmanaged dependency", `"api": depends_on.db is not a Compose target in devtools.toml; add commands.db.compose = { service = "db" }`, map[string]string{"api": "api"}, nil},
		{"cycle", `forms a cycle`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["db"]["depends_on"] = map[string]any{"api": map[string]any{"condition": "service_started"}}
		}},
		{"external volume", `"api": volumes[0] volume "outside" is external`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["volumes"] = []any{map[string]any{"type": "volume", "source": "outside", "target": "/data"}}
		}},
		{"driver options", `"api": volumes[0] volume "hostdir" sets a driver or driver_opts`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["volumes"] = []any{map[string]any{"type": "volume", "source": "hostdir", "target": "/data"}}
		}},
		{"state volume reuse", `"api": volumes[0] reuses volume "state" of services Devtools does not manage`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["volumes"] = []any{map[string]any{"type": "volume", "source": "state", "target": "/data"}}
		}},
		{"file secret", `"api": secrets[0] secret "keyfile" must use environment:`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["secrets"] = []any{map[string]any{"source": "keyfile"}}
		}},
		{"unmapped secret", `"api": secrets[0] secret "token" reads OTHER, which [compose] secret_env does not map`, nil, func(_ map[string]map[string]any, top map[string]any) {
			top["secrets"].(map[string]any)["token"] = map[string]any{"name": "shop_token", "environment": "OTHER"}
		}},
		{"engine network", `"api": networks.default is the engine's own network "host"`, nil, func(_ map[string]map[string]any, top map[string]any) {
			top["networks"] = map[string]any{"default": map[string]any{"name": "host", "external": true}}
		}},
		{"nested option", `"api": uses an option Devtools cannot map: unknown field "ipv4_address"`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["networks"] = map[string]any{"default": map[string]any{"ipv4_address": "172.20.0.5"}}
		}},
		{"unused network", `"db": networks.back is used only by managed services, so Compose never creates it`, nil, func(s map[string]map[string]any, top map[string]any) {
			top["networks"].(map[string]any)["back"] = map[string]any{"name": "shop_back"}
			s["db"]["networks"] = map[string]any{"back": nil}
		}},
		{"restarted dependent", `"api": depends_on.db restart: true is not supported`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["depends_on"] = map[string]any{"db": map[string]any{"condition": "service_healthy", "required": true, "restart": true}}
		}},
		{"optional dependency", `"api": depends_on.db required: false is not supported`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["depends_on"] = map[string]any{"db": map[string]any{"condition": "service_healthy", "required": false}}
		}},
		{"healthcheck without a test", `"api": healthcheck has no test`, nil, func(s map[string]map[string]any, _ map[string]any) {
			s["api"]["healthcheck"] = map[string]any{"interval": "5s"}
		}},
		{"missing service", `"web": is selected by commands.web.compose but is not a service in Compose profile "managed"; add profiles: [managed] to it`, map[string]string{"api": "api", "db": "db", "web": "web"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := parse(t, model)
			if tc.change != nil {
				m = edit(t, tc.change)
			}
			targets := tc.targets
			if targets == nil {
				targets = map[string]string{"api": "api", "db": "db"}
			}
			p := shopContext(targets)
			var lines []string
			for _, r := range m.Check(p) {
				lines = append(lines, r.Error())
			}
			joined := strings.Join(lines, "\n")
			if !strings.Contains(joined, tc.want) {
				t.Fatalf("want %q in:\n%s", tc.want, joined)
			}
			for _, line := range lines {
				if strings.Contains(line, "\n") {
					t.Fatalf("rejection spans lines: %q", line)
				}
			}
		})
	}
}

func TestConfigArgsSelectManagedProfile(t *testing.T) {
	want := []string{"compose", "--project-directory", "/workspace", "--project-name", "shop", "--profile", "managed", "config", "--format", "json"}
	if got := ConfigArgs("/workspace", "shop"); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

// TestComposeCLIOutput reads the real Compose CLI so that a change in its
// JSON form fails here rather than in a running controller.
func TestComposeCLIOutput(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI is not installed")
	}
	if out, err := exec.Command("docker", "compose", "version", "--short").Output(); err != nil || strings.TrimSpace(string(out)) == "" {
		t.Skip("docker compose is not available")
	}
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".env", "TAG=1.2\n")
	write("app.env", "FROM_FILE=1\n")
	write("app/.keep", "")
	write("compose.yaml", `name: adapterprobe
services:
  devtools:
    image: busybox:1.37
  api:
    profiles: [managed]
    image: busybox:${TAG}
    command: ["sh", "-c", "echo $$HOME"]
    env_file: app.env
    environment:
      PRICE: "$$5"
    healthcheck:
      test: ["CMD-SHELL", "test -n $$HOME"]
    networks:
      default:
        aliases: ["api$$x"]
    volumes: ["data:/data$$v"]
    secrets:
      - source: token
        mode: 0400
      - source: token
        target: "t$$s"
    develop:
      watch:
        - action: sync
          path: ./app
          target: /app$$t
          ignore: ["x$$y"]
  worker:
    profiles: [managed]
    build: ./worker
    pull_policy: build
    volumes: [data:/data]
    restart: on-failure:3
    mem_limit: 512m
    memswap_limit: -1
    mem_reservation: 64m
    cpus: 0.5
    pids_limit: 100
    shm_size: 256m
    ulimits: {nproc: 65535, nofile: {soft: 1024, hard: 2048}}
    read_only: true
    tmpfs: ["/tmp:size=64m,mode=1777", /run]
    cap_drop: [ALL]
    cap_add: [CHOWN]
    security_opt: ["no-new-privileges:true"]
    extra_hosts: ["host.docker.internal:host-gateway", "v6.test:[::1]", "a.test=1.2.3.4"]
    init: true
    stop_signal: SIGINT
    stop_grace_period: 1m30s
    logging: {driver: json-file, options: {max-size: 10m}}
    expose: ["3000"]
    develop:
      watch: [{action: sync, path: ./app.env, target: /srv/app.env}]
  limited:
    profiles: [managed]
    image: busybox:1.37
    restart: "no"
    deploy:
      resources:
        limits: {memory: 512M, cpus: "0.25", pids: 50}
        reservations: {memory: 64M, cpus: "0.1"}
volumes:
  data: {}
secrets:
  token:
    environment: TOKEN_SRC
`)
	write("worker/Dockerfile", "FROM busybox:1.37\n")
	run := func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Env = append(os.Environ(), "COMPOSE_PROJECT_NAME=")
		return cmd.Output()
	}
	// Compose resolves only the first link of a watch path, so a checkout
	// linked below another link must still place it inside the project.
	links := t.TempDir()
	if err := os.Mkdir(filepath.Join(links, "home"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("home", filepath.Join(links, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(links, "home", "checkout")); err != nil {
		t.Fatal(err)
	}
	m, err := Load(context.Background(), run, filepath.Join(links, "alias", "checkout"), "")
	if err != nil {
		t.Fatal(err)
	}
	// worker shares data with api; managed services may share volumes.
	p := shopContext(map[string]string{"api": "api", "worker": "worker", "limited": "limited"})
	rejected := m.Check(p)
	if len(rejected) != 1 || rejected[0].Error() != `Compose service "worker": develop.watch[0] watches a single file, which cannot be written into a read_only container; watch its directory` {
		t.Fatal(rejected)
	}
	delete(m.services["worker"], "develop")
	if rejections := m.Check(p); len(rejections) != 0 {
		t.Fatal(rejections)
	}
	spec, rejections := m.Spec(p, "api", dockerspec.KindService)
	if len(rejections) != 0 {
		t.Fatal(rejections)
	}
	if spec.Project != "adapterprobe" || spec.Image.Ref != "busybox:1.2" || spec.Env["FROM_FILE"] != "1" {
		t.Fatalf("interpolation and env_file %+v %v", spec.Image, spec.Env)
	}
	// Compose re-escapes `$$` in every string field of its JSON output.
	if !reflect.DeepEqual(spec.Cmd, []string{"sh", "-c", "echo $HOME"}) || spec.Env["PRICE"] != "$5" || spec.Ready == nil || spec.Ready.Test[1] != "test -n $HOME" {
		t.Fatalf("dollar escape %q %v %+v", spec.Cmd, spec.Env, spec.Ready)
	}
	if len(spec.Secrets) != 2 || spec.Secrets[0].Mode != 0o400 || spec.Secrets[0].Target != "/run/secrets/token" || spec.Secrets[1].Target != "/run/secrets/t$s" || spec.Secrets[1].Mode != 0o444 {
		t.Fatalf("secret %+v", spec.Secrets)
	}
	if len(spec.Sync) != 1 || spec.Sync[0].Path != "app" || spec.Sync[0].Target != "/app$t" || !reflect.DeepEqual(spec.Sync[0].Ignore, []string{"x$y"}) {
		t.Fatalf("watch %+v", spec.Sync)
	}
	if len(spec.Volumes) != 1 || spec.Volumes[0].Target != "/data$v" || len(spec.Networks) != 1 || !reflect.DeepEqual(spec.Networks[0].Aliases, []string{"api$x"}) {
		t.Fatalf("volume and alias escapes %+v %+v", spec.Volumes, spec.Networks)
	}
	worker, rejections := m.Spec(p, "worker", dockerspec.KindJob)
	if len(rejections) != 0 || worker.Image.Ref != "adapterprobe-worker" || !worker.Image.Build {
		t.Fatalf("built worker %+v %v", worker.Image, rejections)
	}
	yes, grace := true, 90
	if want := (dockerspec.Runtime{
		Restart: "on-failure", RestartRetries: 3, Memory: 512 << 20, MemorySwap: -1, MemoryReservation: 64 << 20, NanoCPUs: 5e8, PidsLimit: 100, ShmSize: 256 << 20,
		Ulimits:  []dockerspec.Ulimit{{Name: "nofile", Soft: 1024, Hard: 2048}, {Name: "nproc", Soft: 65535, Hard: 65535}},
		ReadOnly: true, Tmpfs: map[string]string{"/tmp": "size=64m,mode=1777", "/run": ""},
		CapAdd: []string{"CHOWN"}, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"},
		ExtraHosts: []string{"a.test:1.2.3.4", "host.docker.internal:host-gateway", "v6.test:::1"},
		Init:       &yes, StopSignal: "SIGINT", StopSeconds: &grace,
		Logging: &dockerspec.Logging{Driver: "json-file", Options: map[string]string{"max-size": "10m"}},
	}); !reflect.DeepEqual(worker.Runtime, want) {
		t.Fatalf("runtime\n got %+v\nwant %+v", worker.Runtime, want)
	}
	limited, rejections := m.Spec(p, "limited", dockerspec.KindService)
	if want := (dockerspec.Runtime{Memory: 512 << 20, MemoryReservation: 64 << 20, NanoCPUs: 25e7, PidsLimit: 50}); len(rejections) != 0 || !reflect.DeepEqual(limited.Runtime, want) {
		t.Fatalf("deploy limits %+v %v", limited.Runtime, rejections)
	}
}

// TestWatchPathFollowsLinks rejects a watch path that is a link inside the
// project pointing outside it; Compose prints such paths unresolved.
func TestWatchPathFollowsLinks(t *testing.T) {
	project, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(project, "esc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(project, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A dangling link out of the project, and a link loop.
	if err := os.Symlink(filepath.Join(outside, "missing"), filepath.Join(project, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop", filepath.Join(project, "loop")); err != nil {
		t.Fatal(err)
	}
	project = realPath(project)
	for _, tc := range []struct{ path, want string }{{"esc", "is outside the project directory"}, {"esc/missing", "is outside the project directory"}, {"dangling", "is outside the project directory"}, {"dangling/below", "is outside the project directory"}, {"loop", "is outside the project directory"}, {"app", ""}, {"app/missing", ""}} {
		model := strings.ReplaceAll(model, `"path": "/workspace/app"`, `"path": `+strconvQuote(filepath.Join(project, tc.path)))
		m, err := Parse([]byte(model), project)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, r := range m.Check(shopContext(map[string]string{"api": "api", "db": "db"})) {
			lines = append(lines, r.Error())
		}
		joined := strings.Join(lines, "\n")
		if tc.want == "" && joined != "" || tc.want != "" && !strings.Contains(joined, tc.want) {
			t.Fatalf("%s: want %q, got %q", tc.path, tc.want, joined)
		}
	}
}

// TestInsideRecognizesEverySpellingOfTheProject covers a checkout reached
// through two links. Compose prints it as given, physical, or with only the
// first link resolved.
func TestInsideRecognizesEverySpellingOfTheProject(t *testing.T) {
	root := realPath(t.TempDir())
	for _, dir := range []string{"disk/project/app", "disk/other", "home"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"alias":                "home",
		"home/checkout":        filepath.Join(root, "disk", "project"),
		"disk/project/escape":  filepath.Join(root, "disk", "other"),
		"disk/project/current": "app",
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	m, err := Parse([]byte(model), filepath.Join(root, "alias", "checkout"))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "disk", "project"); m.Directory != want {
		t.Fatalf("directory %s, want %s", m.Directory, want)
	}
	for _, project := range []string{"alias/checkout", "home/checkout", "disk/project"} {
		for path, want := range map[string]string{".": ".", "app": "app", "app/missing": "app/missing", "current": "current", "escape": "", "escape/missing": "", "../other": "", "..": ""} {
			relative, inside := m.inside(filepath.Join(root, project, path))
			if inside != (want != "") || inside && filepath.ToSlash(relative) != want {
				t.Errorf("%s from %s: %q %v, want %q", path, project, relative, inside, want)
			}
		}
	}
}

func strconvQuote(s string) string {
	data, _ := json.Marshal(s)
	return string(data)
}
