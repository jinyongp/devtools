package project

import (
	"strings"
	"testing"
)

const composeBase = `profile = "app"

[ports.web]
port = 3000

[proxies.web]
host = "web.localhost"
port = "web"

[proxies.api]
host = "api.${instance.alias}.${profile}.localhost"
compose = { service = "api", port = 3000 }
`

func TestComposeTargetsParse(t *testing.T) {
	config := composeBase + `
[compose]
secret_env = { DVT_DB_PASSWORD = "DB_PASSWORD" }

[ingress]
port = 9443
shared = true

[commands.api]
compose = { service = "api" }
secs = ["DB_PASSWORD"]
bind = { PUBLIC_URL = { proxy = "api" }, LABEL = { template = "api" } }

[commands.test]
compose = { service = "tools" }
exec = ["pnpm", "test"]

[commands.dev]
exec = ["pnpm", "dev"]
serve = ["web"]
bind = { URL = { proxy = "web" } }
`
	got, err := parse([]byte(config), "/project/devtools.toml", "/project")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !got.Commands["api"].Docker() || got.Commands["api"].Mode() != "docker" || got.Commands["dev"].Mode() != "host" {
		t.Fatalf("modes: %+v", got.Commands)
	}
	// Host routing must never see a Compose endpoint.
	if _, ok := got.Proxies["api"]; ok || got.Proxies["web"].Port != "web" || got.DockerProxies["api"].Compose.Port != 3000 {
		t.Fatalf("proxies host=%+v docker=%+v", got.Proxies, got.DockerProxies)
	}
	if ingress := got.Ingress.WithDefaults(); ingress.Port != 9443 || !ingress.Shared || ingress.Service != DefaultIngressService || ingress.DashboardHost != DefaultDashboardHost {
		t.Fatalf("ingress defaults: %+v", ingress)
	}
	if got.Compose.SecretEnv["DVT_DB_PASSWORD"] != "DB_PASSWORD" {
		t.Fatalf("compose settings: %+v", got.Compose)
	}
}

func TestComposeTargetsRejectHostOnlyFields(t *testing.T) {
	cases := map[string]string{
		"exec missing on host command":    "[commands.x]\ninject = true\n",
		"proxy with port and compose":     "[proxies.both]\nhost = \"b.localhost\"\nport = \"web\"\ncompose = { service = \"api\", port = 1 }\n",
		"compose proxy with listener":     "[proxies.l]\nhost = \"l.localhost\"\nlistener = \"main\"\ncompose = { service = \"api\", port = 1 }\n",
		"compose proxy port out of range": "[proxies.p]\nhost = \"p.localhost\"\ncompose = { service = \"api\", port = 70000 }\n",
		"compose service name":            "[commands.x]\ncompose = { service = \"a b\" }\n",
		"ready":                           "[commands.x]\ncompose = { service = \"api\" }\nready = { exec = [\"true\"] }\n",
		"serve":                           "[commands.x]\ncompose = { service = \"api\" }\nserve = [\"web\"]\n",
		"tool_overrides":                  "[tools.node]\nexecutable = \"node\"\n[commands.x]\ncompose = { service = \"api\" }\ntools = [\"node\"]\ntool_overrides = { node = { version = \">=20\" } }\n",
		"host port binding":               "[commands.x]\ncompose = { service = \"api\" }\nbind = { PORT = { port = \"web\" } }\n",
		"host proxy binding":              "[commands.x]\ncompose = { service = \"api\" }\nbind = { URL = { proxy = \"web\" } }\n",
		"host command binds compose":      "[commands.x]\nexec = [\"pnpm\", \"dev\"]\nbind = { URL = { proxy = \"api\" } }\n",
		"ingress port":                    "[ingress]\nport = 0\n",
		"ingress host":                    "[ingress]\ndashboard_host = \"Dash.localhost\"\n",
		"secret_env name":                 "[compose]\nsecret_env = { DVT = \"not-a-key\" }\n",
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parse([]byte(composeBase+extra), "/project/devtools.toml", "/project")
			if err == nil || err.Code != "invalid_config" {
				t.Fatalf("accepted %s: %v", name, err)
			}
		})
	}
	legacy := "profile = \"app\"\n[commands.x]\ncompose = { service = \"api\" }\n[commands.x.requirements]\nvars = [\"A\"]\n"
	_, err := parse([]byte(legacy), "/project/devtools.toml", "/project")
	if err == nil || !strings.Contains(err.Message, "remove requirements") {
		t.Fatalf("legacy requirements: %v", err)
	}
}
