package dockerctl

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

// Published is where the host reaches the gateway.
type Published struct {
	Port int `json:"port"`
	// Loopback is set when every host address is a loopback address.
	Loopback bool `json:"loopback"`
}

// Published finds the host port Compose gave the gateway's container port.
// Compose creates that container, so it is found by its labels; it is only
// read, never managed.
func (c *Controller) Published(ctx context.Context, service string, port int) (Published, error) {
	list, err := c.Engine.ListContainers(ctx, map[string]string{dockerspec.LabelProject: c.Project, dockerspec.LabelService: service})
	if err != nil {
		return Published{}, c.engineFailure(err)
	}
	running := false
	for _, summary := range list {
		if summary.State != "running" || summary.Labels[dockerspec.LabelOneoff] == "True" {
			continue
		}
		container, err := c.Engine.InspectContainer(ctx, summary.ID)
		if dockerengine.IsNotFound(err) {
			continue
		}
		if err != nil {
			return Published{}, c.engineFailure(err)
		}
		running = true
		found := Published{Loopback: true}
		for _, binding := range container.NetworkSettings.Ports[strconv.Itoa(port)+"/tcp"] {
			number, err := strconv.Atoi(binding.HostPort)
			if err != nil || number < 1 {
				continue
			}
			address, err := netip.ParseAddr(binding.HostIP)
			found.Loopback = found.Loopback && err == nil && address.IsLoopback()
			// IPv4 and IPv6 may get different random ports; browsers try
			// both families for a .localhost name, so either answers.
			if found.Port == 0 || err == nil && address.Is4() {
				found.Port = number
			}
		}
		if found.Port != 0 {
			return found, nil
		}
	}
	next := []string{"docker", "compose", "-p", c.Project, "up", "-d", "--wait", service}
	if !running {
		return Published{}, &Failure{Code: "gateway_not_running", Message: "The Compose service " + service + " that [ingress] names is not running.", Next: next}
	}
	return Published{}, &Failure{Code: "gateway_unpublished", Message: fmt.Sprintf(`The Compose service %s does not publish the gateway; add ports: ["127.0.0.1::%d"] to it, then recreate it.`, service, port), Next: next}
}
