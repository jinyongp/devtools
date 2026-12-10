package configedit

import (
	"slices"
	"testing"
)

// TestComposeEditImpact keeps host-only and Docker-only settings from marking
// commands of the other mode as affected, while shared context reaches both.
func TestComposeEditImpact(t *testing.T) {
	path, rev := fixture(t, `profile = "app"
[ports.web]
port = 3000
[proxies.web]
host = "web.localhost"
port = "web"
[proxies.api]
host = "api.localhost"
compose = { service = "api", port = 3000 }
[commands.dev]
exec = ["node", "dev.mjs"]
serve = ["web"]
[commands.api]
compose = { service = "api" }
`)
	for _, tc := range []struct {
		name string
		op   Operation
		want []string
	}{
		{"host proxy", Operation{Op: "proxy.update", Name: "web", Value: map[string]any{"host": "site.localhost"}}, []string{"dev"}},
		{"compose proxy", Operation{Op: "proxy.update", Name: "api", Value: map[string]any{"host": "backend.localhost"}}, []string{"api"}},
		{"ingress", Operation{Op: "project.update", Value: map[string]any{"ingress": map[string]any{"port": int64(9443)}}}, []string{"api"}},
		{"shared bundle", Operation{Op: "project.update", Value: map[string]any{"bundle": "none"}}, []string{"api", "dev"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := edit(t, path, rev, true, tc.op).Impact.Commands; !slices.Equal(got, tc.want) {
				t.Errorf("impact %v, want %v", got, tc.want)
			}
		})
	}
}
