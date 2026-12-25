package dockermode

import (
	"sort"

	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/project"
)

// Ingress is how a Docker mode project is reached from the host: the
// dashboard and the Compose proxies, all served by the HTTPS gateway.
type Ingress struct {
	Alias string `json:"alias"`
	// Dashboard is the dashboard address without a login link. Addresses are
	// empty until the gateway's host port is known.
	Dashboard     string         `json:"dashboard,omitempty"`
	Proxies       []IngressProxy `json:"proxies"`
	DashboardHost string         `json:"-"`
	// Local is set when the host publishes the gateway only on loopback.
	Local bool `json:"-"`
	// Shared is set when the addresses go through the shared entrance.
	Shared bool `json:"shared,omitempty"`
	// Condition explains missing addresses, or why addresses that should go
	// through the shared entrance use the project's own port.
	Condition *Condition `json:"condition,omitempty"`
}

// Served are all hosts the gateway answers for.
func (i Ingress) Served() []string {
	hosts := []string{i.DashboardHost}
	for _, proxy := range i.Proxies {
		hosts = append(hosts, proxy.Host)
	}
	return hosts
}

// GatewayState is what the devtools service says about its gateway.
type GatewayState struct {
	// Condition keeps the service from being ready.
	Condition *Condition `json:"condition"`
	// Entrance is set for a project that shares the entrance.
	Entrance *EntranceState `json:"entrance,omitempty"`
}

// EntranceState is the last answer about the shared entrance: the authority
// that signs .localhost hosts, in DER, or the condition that keeps the
// project on its own port.
type EntranceState struct {
	Authority []byte     `json:"authority,omitempty"`
	Condition *Condition `json:"condition,omitempty"`
}

// IngressProxy is one Compose proxy and the address browsers use for it.
type IngressProxy struct {
	Name       string             `json:"name"`
	Service    string             `json:"service"`
	Port       int                `json:"port"`
	URL        string             `json:"url,omitempty"`
	Host       string             `json:"host"`
	HostPolicy network.HostPolicy `json:"-"`
}

// Hosts expands the host templates of a project for one instance alias. guide
// is the in-container command prefix, and compose the project name.
func Hosts(p project.Context, alias, compose string, guide []string) (Ingress, *Condition) {
	settings := project.Ingress{}
	if p.Ingress != nil {
		settings = *p.Ingress
	}
	settings = settings.WithDefaults()
	out := Ingress{Alias: alias, Proxies: []IngressProxy{}}
	seen := map[string]string{}
	expand := func(field, template, proxy string) (string, *Condition) {
		host, e := project.Expand(template, func(key string) (string, bool) {
			switch key {
			case "profile":
				return p.Profile, true
			case "instance.alias":
				return alias, true
			case "proxy":
				return proxy, proxy != ""
			}
			return "", false
		})
		if e == nil && network.ValidHost(host) {
			if other, taken := seen[host]; taken {
				return "", &Condition{Code: "host_conflict", Message: field + " and " + other + " in devtools.toml both use the host " + host + "; give each its own.", Detected: host, Next: append(append([]string{}, guide...), "docker", "serve", "check")}
			}
			seen[host] = field
			return host, nil
		}
		if e == nil && !ValidAlias(alias) {
			return "", &Condition{Code: "host_invalid", Message: "The instance alias " + alias + " cannot be part of a host name; use lowercase letters, digits and inner hyphens.", Detected: alias, Next: append(append([]string{}, guide...), "instance", "name", AliasFor(compose))}
		}
		return "", &Condition{Code: "host_invalid", Message: field + " in devtools.toml does not make a valid host name; set a host of lowercase letters, digits and hyphens that uses only ${profile}, ${proxy} and ${instance.alias}.", Detected: host, Next: append(append([]string{}, guide...), "docker", "serve", "check")}
	}
	var condition *Condition
	if out.DashboardHost, condition = expand("[ingress] dashboard_host", settings.DashboardHost, ""); condition != nil {
		return out, condition
	}
	names := make([]string, 0, len(p.DockerProxies))
	for name := range p.DockerProxies {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		proxy := p.DockerProxies[name]
		host, condition := expand("proxies."+name+".host", proxy.Host, name)
		if condition != nil {
			return out, condition
		}
		out.Proxies = append(out.Proxies, IngressProxy{Name: name, Service: proxy.Compose.Service, Port: proxy.Compose.Port, Host: host, HostPolicy: proxy.HostPolicy})
	}
	return out, nil
}

// Publish fills in the addresses for the gateway's host port.
func (i *Ingress) Publish(port int, local bool) {
	i.Local = local
	i.Dashboard, _ = network.RouteURL(i.DashboardHost, 0, port)
	for n := range i.Proxies {
		i.Proxies[n].URL, _ = network.RouteURL(i.Proxies[n].Host, 0, port)
	}
}
