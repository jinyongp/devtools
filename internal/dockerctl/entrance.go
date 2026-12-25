package dockerctl

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerspec"
	"github.com/jinyongp/devtools/internal/entrance"
)

// labelEntrance holds the contract of an entrance; it also tells a
// container of the same name that Devtools did not make.
const labelEntrance = dockerspec.OwnerPrefix + "entrance"

// EntranceRequest asks for the hosts a project's gateway serves to be
// reached through the shared entrance.
type EntranceRequest struct {
	// Service and Port name the gateway's Compose service and container port.
	Service string
	Port    int
	// PublicKey is the gateway's PKIX public key.
	PublicKey []byte
	// Hosts is empty for a project that leaves the entrance.
	Hosts []string
}

// Entrance is what a registered gateway needs: the shared authority and a
// certificate for each .localhost host, all in DER.
type Entrance struct {
	Authority    []byte            `json:"authority,omitempty"`
	Certificates map[string][]byte `json:"certificates,omitempty"`
}

// Entrances keeps the last registration, so that asking again only checks
// that it still holds. It starts empty with the control service.
type Entrances struct {
	// Name and HostPort replace the entrance's own in tests.
	Name     string
	HostPort int

	mu sync.Mutex
	// joined is set while the entrance may be on the project's networks,
	// also when the project could not be registered.
	joined bool
	key    string
	at     time.Time
	last   Entrance
}

func (s *Entrances) name() string {
	if s.Name != "" {
		return s.Name
	}
	return entrance.Container
}

func (s *Entrances) hostPort() string {
	if s.HostPort != 0 {
		return strconv.Itoa(s.HostPort)
	}
	return strconv.Itoa(entrance.HostPort)
}

// entranceReuse is how long one registration serves; certificates last 30
// days.
const entranceReuse = 24 * time.Hour

// running lists the running containers of a Compose service.
func (c *Controller) running(ctx context.Context, service string) ([]dockerengine.Container, error) {
	list, err := c.Engine.ListContainers(ctx, map[string]string{dockerspec.LabelProject: c.Project, dockerspec.LabelService: service})
	if err != nil {
		return nil, c.engineFailure(err)
	}
	var out []dockerengine.Container
	for _, summary := range list {
		if summary.State != "running" || summary.Labels[dockerspec.LabelOneoff] == "True" {
			continue
		}
		container, err := c.Engine.InspectContainer(ctx, summary.ID)
		if dockerengine.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, c.engineFailure(err)
		}
		out = append(out, container)
	}
	return out, nil
}

// Enter makes the entrance run, joins it to the gateway's network and
// registers the gateway. The entrance joins the project and never the other
// way round: a container cannot start again once a network it was attached
// to is gone, and the entrance is made anew instead of started again.
func (c *Controller) Enter(ctx context.Context, r EntranceRequest, s *Entrances) (Entrance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(r.Hosts) == 0 {
		return Entrance{}, c.leave(ctx, s)
	}
	gateways, err := c.running(ctx, r.Service)
	if err != nil {
		return Entrance{}, err
	}
	if len(gateways) == 0 {
		return Entrance{}, c.gatewayStopped(r.Service)
	}
	for attempt := 0; ; attempt++ {
		out, err := c.enter(ctx, r, gateways[0], s)
		// The entrance ended meanwhile, or another project replaced it.
		if again := dockerengine.IsNotFound(err) || dockerengine.IsConflict(err); !again || attempt == 10 {
			var known *Failure
			if err == nil || errors.As(err, &known) {
				return out, err
			}
			if dockerengine.Unreachable(err) {
				return out, c.engineFailure(err)
			}
			return out, &Failure{Code: "entrance_failed", Message: "The shared HTTPS entrance is not available: " + oneLine(err.Error())}
		}
		select {
		case <-ctx.Done():
			return Entrance{}, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (c *Controller) enter(ctx context.Context, r EntranceRequest, gateway dockerengine.Container, s *Entrances) (Entrance, error) {
	shared, err := c.entrance(ctx, s)
	if err != nil {
		return Entrance{}, err
	}
	// A network both are on already, else the gateway's first.
	network := ""
	for _, name := range slices.Sorted(maps.Keys(gateway.NetworkSettings.Networks)) {
		if gateway.NetworkSettings.Networks[name].IPAddress == "" {
			continue
		}
		if _, joined := shared.NetworkSettings.Networks[name]; joined {
			network = name
			break
		}
		if network == "" {
			network = name
		}
	}
	if network == "" {
		return Entrance{}, &Failure{Code: "entrance_failed", Message: "The Compose service " + r.Service + " has no network with an IPv4 address, which the shared HTTPS entrance needs to reach it."}
	}
	s.joined = true
	if _, joined := shared.NetworkSettings.Networks[network]; !joined {
		if err := c.Engine.ConnectNetwork(ctx, gateway.NetworkSettings.Networks[network].NetworkID, shared.ID); err != nil {
			// The engine refuses a second attachment with 403.
			var refused *dockerengine.Error
			if !errors.As(err, &refused) || refused.Status != 403 {
				return Entrance{}, err
			}
		}
	}
	upstream := net.JoinHostPort(gateway.NetworkSettings.Networks[network].IPAddress, strconv.Itoa(r.Port))
	argv := []string{"devtools", "--format", "json", "docker", "entrance", "register", "--project", c.Project, "--upstream", upstream, "--public-key", base64.StdEncoding.EncodeToString(r.PublicKey)}
	for _, host := range slices.Sorted(slices.Values(r.Hosts)) {
		argv = append(argv, "--host", host)
	}
	key := shared.ID + "\n" + strings.Join(argv, "\n")
	if s.key == key && time.Since(s.at) < entranceReuse {
		return s.last, nil
	}
	var stdout, stderr bytes.Buffer
	if _, err := c.Engine.Exec(ctx, shared.ID, "", argv, &stdout, &stderr); err != nil {
		return Entrance{}, err
	}
	// A failure is written to stderr.
	output := stdout.Bytes()
	if len(output) == 0 {
		output = stderr.Bytes()
	}
	if len(output) == 0 {
		// An entrance that ends takes its commands with it, before the engine
		// shows that it ended.
		return Entrance{}, &dockerengine.Error{Status: 409, Message: "the registration gave no answer"}
	}
	var answer struct {
		OK   bool `json:"ok"`
		Data struct {
			Item Entrance `json:"item"`
		} `json:"data"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(output, &answer); err != nil {
		return Entrance{}, &Failure{Code: "entrance_failed", Message: "The shared HTTPS entrance did not register this project: " + oneLine(string(output))}
	}
	switch {
	case answer.Error.Code == "entrance_host_taken":
		return Entrance{}, &Failure{Code: "entrance_host_taken", Message: answer.Error.Message + " Until it stops or this project has another host in devtools.toml, the addresses keep this project's own port."}
	case !answer.OK:
		return Entrance{}, &Failure{Code: "entrance_failed", Message: "The shared HTTPS entrance did not register this project: " + answer.Error.Message}
	}
	s.key, s.at, s.last = key, time.Now(), answer.Data.Item
	return s.last, nil
}

// Leave is for a control service that stops: Compose may be about to remove
// the project's networks, and cannot while the entrance is on them.
func (c *Controller) Leave(ctx context.Context, s *Entrances) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.joined {
		return nil
	}
	return c.leave(ctx, s)
}

// leave takes the entrance off the networks Compose made for the project.
// An external one may carry the connections of other projects. The entrance
// ends by itself once no project is left.
func (c *Controller) leave(ctx context.Context, s *Entrances) error {
	s.key = ""
	shared, err := c.Engine.InspectContainer(ctx, s.name())
	if dockerengine.IsNotFound(err) || err == nil && shared.Config.Labels[labelEntrance] == "" {
		s.joined = false
		return nil
	}
	if err != nil {
		return c.engineFailure(err)
	}
	for name := range shared.NetworkSettings.Networks {
		network, err := c.Engine.InspectNetwork(ctx, name)
		if dockerengine.IsNotFound(err) {
			continue
		}
		if err != nil {
			return c.engineFailure(err)
		}
		if network.Labels[dockerspec.LabelProject] != c.Project {
			continue
		}
		if err := c.Engine.DisconnectNetwork(ctx, network.ID, shared.ID); err != nil && !dockerengine.IsNotFound(err) {
			return c.engineFailure(err)
		}
	}
	s.joined = false
	return nil
}

// entrance returns the running entrance, made or started now if needed.
// Conflicts and missing objects mean that another project's control service
// did the same at the same time; the caller asks again.
func (c *Controller) entrance(ctx context.Context, s *Entrances) (dockerengine.Container, error) {
	shared, err := c.Engine.InspectContainer(ctx, s.name())
	if err != nil && !dockerengine.IsNotFound(err) {
		return shared, err
	}
	id := shared.ID
	if err == nil {
		contract, unknown := strconv.Atoi(shared.Config.Labels[labelEntrance])
		if unknown != nil {
			return shared, &Failure{Code: "entrance_name_taken", Message: "A container named " + s.name() + " that Devtools did not create keeps the shared HTTPS entrance from starting; rename or remove it.", Next: []string{"docker", "container", "rename", s.name(), s.name() + "-old"}}
		}
		if contract < entrance.Contract {
			// A newer entrance also serves the projects of older versions,
			// which register again with it.
			if err := c.Engine.RemoveContainer(ctx, id); err != nil {
				return shared, err
			}
			id = ""
		} else if shared.Up() {
			return shared, nil
		}
	}
	if id == "" {
		self, err := c.running(ctx, ControlService)
		if err != nil {
			return shared, err
		}
		if len(self) == 0 {
			return shared, &Failure{Code: "entrance_failed", Message: "The engine does not show the " + ControlService + " container whose image the shared HTTPS entrance runs."}
		}
		if id, err = c.Engine.CreateContainer(ctx, s.name(), entranceConfig(self[0].Image, s)); err != nil {
			return shared, err
		}
	}
	if err := c.Engine.StartContainer(ctx, id); err != nil {
		return shared, s.startFailure(err)
	}
	return c.Engine.InspectContainer(ctx, id)
}

func entranceConfig(image string, s *Entrances) dockerengine.ContainerConfig {
	init, port := true, strconv.Itoa(entrance.Port)+"/tcp"
	return dockerengine.ContainerConfig{
		Image:        image,
		Cmd:          []string{"docker", "entrance"},
		Labels:       map[string]string{labelEntrance: strconv.Itoa(entrance.Contract)},
		ExposedPorts: map[string]struct{}{port: {}},
		HostConfig: dockerengine.HostConfig{
			// It ends when no project uses it and leaves nothing but its
			// volume, so nothing is ever started again in an old state.
			AutoRemove:     true,
			Init:           &init,
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges"},
			PortBindings:   map[string][]dockerengine.PortBinding{port: {{HostIP: "127.0.0.1", HostPort: s.hostPort()}}},
			Mounts:         []dockerengine.Mount{{Type: "volume", Source: s.name(), Target: "/var/lib/devtools"}},
		},
		// The published port stays with this network while projects come
		// and go.
		Networking: &dockerengine.Networking{Endpoints: map[string]dockerengine.Endpoint{"bridge": {GwPriority: 100}}},
	}
}

// startFailure explains the one thing an entrance needs that a computer may
// not have. The engine has removed the container that could not start.
func (s *Entrances) startFailure(err error) error {
	var engine *dockerengine.Error
	if !errors.As(err, &engine) {
		return err
	}
	text := strings.ToLower(engine.Message)
	switch {
	case strings.Contains(text, "privileged port"), strings.Contains(text, "bind") && strings.Contains(text, "permission denied"):
		return &Failure{Code: "entrance_port_denied", Message: fmt.Sprintf("This Docker engine may not open port %s, as a rootless engine may not by default, so the addresses keep this project's own port.", s.hostPort())}
	case strings.Contains(text, "port is already allocated"), strings.Contains(text, "address already in use"), strings.Contains(text, "ports are not available"):
		return &Failure{Code: "entrance_port_in_use", Message: fmt.Sprintf("Another program uses port %s, so the addresses keep this project's own port; stop that program and Devtools takes the port within a minute. If the command lists no container, a program outside Docker uses it.", s.hostPort()), Next: []string{"docker", "ps", "--filter", "publish=" + s.hostPort()}}
	}
	return err
}
