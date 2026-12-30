package project

import (
	"github.com/jinyongp/devtools/internal/lazyregexp"
	"github.com/jinyongp/devtools/internal/network"
)

// ComposeServicePattern follows the Compose specification's service names.
const ComposeServicePattern = `^[A-Za-z0-9._-]{1,128}$`

var composeServicePattern = lazyregexp.New(ComposeServicePattern)

const (
	DefaultDashboardHost  = "devtools.${instance.alias}.${profile}.localhost"
	DefaultIngressService = "devtools"
	DefaultIngressPort    = 8443
)

// ComposeSettings holds Docker mode inputs that are not tied to one command.
type ComposeSettings struct {
	SecretEnv map[string]string `toml:"secret_env,omitempty"`
}

// Ingress describes the Docker mode gateway service. Unset fields use defaults.
type Ingress struct {
	DashboardHost string `toml:"dashboard_host,omitempty"`
	Service       string `toml:"service,omitempty"`
	Port          int    `toml:"port,omitempty"`
	// Shared serves the project through the one HTTPS port that the
	// projects of an engine share.
	Shared bool `toml:"shared,omitempty"`
}

// ComposeService selects the Compose service that a command manages.
type ComposeService struct {
	Service string `toml:"service" json:"service"`
}

// ComposeEndpoint addresses a container port on the Compose project network.
type ComposeEndpoint struct {
	Service string `toml:"service" json:"service"`
	Port    int    `toml:"port" json:"port"`
}

func ValidComposeService(name string) bool { return composeServicePattern.MatchString(name) }

func validContainerPort(port int) bool { return port >= 1 && port <= 65535 }

// Docker reports whether the command runs as a Compose service in Docker mode.
func (c Command) Docker() bool { return c.Compose != nil }

// Mode names where a configured command runs.
func (c Command) Mode() string {
	if c.Docker() {
		return "docker"
	}
	return "host"
}

func (p Proxy) Docker() bool { return p.Compose != nil }

// splitProxies keeps the declared host map unchanged when no Compose proxy exists.
func splitProxies(all map[string]Proxy) (host, docker map[string]Proxy) {
	for name, proxy := range all {
		if proxy.Docker() {
			if docker == nil {
				docker = map[string]Proxy{}
			}
			docker[name] = proxy
		}
	}
	if docker == nil {
		return all, nil
	}
	for name, proxy := range all {
		if !proxy.Docker() {
			if host == nil {
				host = map[string]Proxy{}
			}
			host[name] = proxy
		}
	}
	return host, docker
}

// dockerProxyReported matches the proxy conditions validateDocker explains, so
// the generic proxy message does not hide the specific one.
func dockerProxyReported(p Proxy) bool {
	return p.Docker() && (p.Port != "" || p.Listener != "" || p.DNS != "" || !ValidComposeService(p.Compose.Service) || !validContainerPort(p.Compose.Port))
}

func (i Ingress) WithDefaults() Ingress {
	if i.DashboardHost == "" {
		i.DashboardHost = DefaultDashboardHost
	}
	if i.Service == "" {
		i.Service = DefaultIngressService
	}
	if i.Port == 0 {
		i.Port = DefaultIngressPort
	}
	return i
}

func validHostTemplate(host string) bool {
	if !ValidNetworkExpression(host, true) {
		return false
	}
	expanded, err := ExpandNetwork(host, func(string) (string, bool) { return "value", true }, func(string) (string, bool) { return "value", true })
	return err == nil && network.ValidHost(expanded)
}

// declaredRequirements records legacy per-command requirements before registry
// resolution replaces every command's requirements with its effective set.
func declaredRequirements(config Config) map[string]bool {
	declared := map[string]bool{}
	for name, command := range config.Commands {
		declared[name] = command.Requirements.Tools != nil || command.Requirements.Vars != nil || command.Requirements.Secs != nil
	}
	return declared
}

// validateDocker reports Docker mode declarations that the schema cannot relate.
func validateDocker(config Config, requirements map[string]bool, add func(reason string, source []string, message string)) {
	if config.Compose != nil {
		for _, key := range sortedKeys(config.Compose.SecretEnv) {
			if !requiredKeyPattern.MatchString(key) || !requiredKeyPattern.MatchString(config.Compose.SecretEnv[key]) {
				add("invalid_value", []string{"compose", "secret_env", key}, "Map a Compose environment name to a vault secret name.")
			}
		}
	}
	if config.Ingress != nil {
		ingress := config.Ingress.WithDefaults()
		if !validHostTemplate(ingress.DashboardHost) {
			add("invalid_value", []string{"ingress", "dashboard_host"}, "The dashboard host must expand to a valid DNS name.")
		}
		if !ValidComposeService(ingress.Service) {
			add("invalid_value", []string{"ingress", "service"}, "The ingress service must be a Compose service name.")
		}
		if !validContainerPort(ingress.Port) {
			add("invalid_value", []string{"ingress", "port"}, "The ingress port must be between 1 and 65535.")
		}
	}
	for _, name := range sortedKeys(config.Proxies) {
		proxy := config.Proxies[name]
		path := []string{"proxies", name}
		if proxy.Compose == nil {
			continue
		}
		if proxy.Port != "" {
			add("invalid_value", path, "Declare either port or compose for the proxy, not both.")
		}
		if proxy.Listener != "" || proxy.DNS != "" {
			add("invalid_value", path, "Compose proxies are served by the Docker gateway; remove listener and dns.")
		}
		if !ValidComposeService(proxy.Compose.Service) || !validContainerPort(proxy.Compose.Port) {
			add("invalid_value", append(path, "compose"), "Set compose.service to a Compose service and compose.port to a container port.")
		}
	}
	for _, name := range sortedKeys(config.Commands) {
		command := config.Commands[name]
		path := []string{"commands", name}
		field := func(key string) []string { return append(append([]string{}, path...), key) }
		for _, key := range sortedKeys(command.Bind) {
			binding := command.Bind[key]
			if binding.Proxy == "" {
				continue
			}
			target, ok := config.Proxies[binding.Proxy]
			if ok && target.Docker() != command.Docker() {
				add("invalid_reference", append(field("bind"), key), "Bind a proxy that runs in the same mode as the command.")
			}
		}
		if !command.Docker() {
			continue
		}
		if !ValidComposeService(command.Compose.Service) {
			add("invalid_value", field("compose"), "Set compose.service to a Compose service name.")
		}
		if command.Ready != nil {
			add("invalid_value", field("ready"), "Compose targets use the Compose healthcheck; remove ready.")
		}
		if len(command.Serve) > 0 {
			add("invalid_value", field("serve"), "Compose publishes container ports; remove serve from the Compose target.")
		}
		if command.ToolOverrides != nil {
			add("invalid_value", field("tool_overrides"), "Compose targets run in their image; remove tool_overrides.")
		}
		if requirements[name] {
			add("invalid_value", field("requirements"), "Compose targets run in their image; remove requirements.")
		}
		for _, key := range sortedKeys(command.Bind) {
			binding := command.Bind[key]
			if binding.Template == nil && (binding.Proxy == "" || binding.Profile != "" || binding.Instance != "") {
				add("invalid_value", append(field("bind"), key), "Compose targets bind proxy URLs or templates, not host ports.")
			}
		}
	}
}
