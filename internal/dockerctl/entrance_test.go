package dockerctl

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/dockerengine"
)

// The messages are what engines answer: Docker Engine for a port a container
// or a program holds, Docker Desktop, and a rootless engine.
func TestEntranceStartFailureNamesThePort(t *testing.T) {
	cases := map[string]string{
		"driver failed programming external connectivity on endpoint x: Bind for 127.0.0.1:443 failed: port is already allocated":                                             "entrance_port_in_use",
		"failed to bind host port 127.0.0.1:443/tcp: address already in use":                                                                                                  "entrance_port_in_use",
		"Ports are not available: exposing port TCP 127.0.0.1:443 -> 127.0.0.1:0: listen tcp4 127.0.0.1:443: bind: An attempt was made to access a socket in a way forbidden": "entrance_port_in_use",
		"error while calling RootlessKit PortManager.AddPort(): cannot expose privileged port 443, you can add 'net.ipv4.ip_unprivileged_port_start=443' to /etc/sysctl.conf": "entrance_port_denied",
	}
	for message, code := range cases {
		var failure *Failure
		if err := (&Entrances{}).startFailure(&dockerengine.Error{Status: 500, Message: message}); !errors.As(err, &failure) || failure.Code != code || !strings.Contains(failure.Message, "443") {
			t.Errorf("%s: %v", message, err)
		}
	}
	other := &dockerengine.Error{Status: 500, Message: "no space left on device"}
	if err := (&Entrances{}).startFailure(other); err != other {
		t.Errorf("another failure became %v", err)
	}
}

func TestEntranceLeavesAForeignContainerAlone(t *testing.T) {
	f := newFixture(t)
	name := f.project + "-entrance"
	docker(t, "run", "-d", "--name", name, "--label", "com.docker.compose.project="+f.project, testImage, "sleep", "3600")
	_, err := f.c.entrance(context.Background(), &Entrances{Name: name})
	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != "entrance_name_taken" {
		t.Fatalf("a foreign container was used: %v", err)
	}
	// The guided command frees the name and keeps the container.
	docker(t, failure.Next[1:]...)
	if _, err := f.engine.InspectContainer(context.Background(), name); !dockerengine.IsNotFound(err) {
		t.Fatalf("the name is still taken: %v", err)
	}
	if kept, err := f.engine.InspectContainer(context.Background(), name+"-old"); err != nil || !kept.Up() {
		t.Fatalf("the foreign container did not survive: %v", err)
	}
}
