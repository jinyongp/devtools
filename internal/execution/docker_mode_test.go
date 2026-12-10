package execution

import (
	"slices"
	"testing"

	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
)

// A stored host execution re-resolved after its command became a Compose
// target must not launch the target's exec override on the host.
func TestResolveHostExecutionRefusesComposeTargets(t *testing.T) {
	p := project.Context{Root: "/work/app", Profile: "app", Commands: map[string]project.Command{
		"api": {Compose: &project.ComposeService{Service: "api"}, Exec: []string{"node", "server.js"}},
		"web": {Exec: []string{"node", "web.js"}},
	}}
	if _, e := ResolveHostExecution(p, "web", nil, nil); e != nil {
		t.Fatalf("host command: %v", e)
	}
	_, e := ResolveHostExecution(p, "api", nil, nil)
	if e == nil || e.Code != "docker_mode_required" {
		t.Fatalf("Compose target resolved for the host: %v", e)
	}
	remedies := e.Details["remedies"].([]protocol.Remedy)
	want := []string{"docker", "compose", "--project-directory", "/work/app", "exec", "devtools", "dvt", "project", "up", "api"}
	if len(remedies) != 1 || !slices.Equal(remedies[0].Argv, want) || remedies[0].Effect != "system_write" {
		t.Fatalf("remedy: %+v", remedies)
	}
}
