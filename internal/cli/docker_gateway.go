package cli

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/ca"
	"github.com/jinyongp/devtools/internal/composeadapter"
	"github.com/jinyongp/devtools/internal/dashboard"
	"github.com/jinyongp/devtools/internal/dockerctl"
	"github.com/jinyongp/devtools/internal/dockermode"
	"github.com/jinyongp/devtools/internal/entrance"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/proxy"
)

// dockerAlias returns the alias of the checkout's instance and, when it has
// none yet, names it after the Compose project. A name the user chose stays.
func (a *App) dockerAlias(ctx context.Context, p project.Context, compose string) (alias string, created bool, failure *protocol.Error) {
	store, e := a.portStore()
	if e != nil {
		return "", false, e
	}
	st, e := store.Read()
	if e != nil {
		return "", false, e
	}
	if i := st.Find(p.Profile, "", p.Root); i != nil && i.Alias != nil {
		return *i.Alias, false, nil
	}
	e = store.Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
		i, e := st.Register(p.Profile, p.Root)
		if e != nil {
			return false, e
		}
		if i.Alias != nil {
			alias = *i.Alias
			return false, nil
		}
		alias, created = dockermode.AliasFor(compose), true
		if st.Find(p.Profile, alias, "") != nil {
			return false, portFailure("instance_conflict")
		}
		i.Alias = &alias
		return true, nil
	})
	return alias, created, e
}

func ingressSettings(p project.Context) project.Ingress {
	if p.Ingress == nil {
		return project.Ingress{}.WithDefaults()
	}
	return p.Ingress.WithDefaults()
}

// dockerAddresses returns the public addresses of the project as the engine
// publishes the gateway now. With an error the ingress still names the hosts
// it could determine.
func (a *App) dockerAddresses(ctx context.Context, p project.Context) (dockermode.Ingress, *protocol.Error) {
	out := dockermode.Ingress{Proxies: []dockermode.IngressProxy{}}
	settings := ingressSettings(p)
	hosts := func(compose string, _ *dockermode.Request) *protocol.Error {
		alias, _, e := a.dockerAlias(ctx, p, compose)
		if e != nil {
			return e
		}
		var condition *dockermode.Condition
		if out, condition = dockermode.Hosts(p, alias, compose, dockerGuide(compose)); condition != nil {
			return dockerConditionError(*condition, "")
		}
		return nil
	}
	var own *dockermode.Condition
	if settings.Shared {
		compose, state, e := a.dockerEntrance(ctx)
		if e != nil {
			return out, e
		}
		if state.Condition == nil {
			if e := hosts(compose, nil); e != nil {
				return out, e
			}
			out.Publish(entrance.HostPort, true)
			out.Shared = true
			return out, nil
		}
		own = state.Condition
	}
	var published dockerctl.Published
	if e := a.callControl(ctx, p.Profile, dockermode.Request{Op: "published", Service: settings.Service, Port: settings.Port}, &published, hosts); e != nil {
		if own != nil {
			e.Message = own.Message + " " + e.Message
		}
		return out, e
	}
	out.Publish(published.Port, published.Loopback)
	out.Condition = own
	return out, nil
}

// dockerEntrance asks the gateway of this container, which alone knows
// whether it is reached through the shared entrance.
func (a *App) dockerEntrance(ctx context.Context) (string, dockermode.EntranceState, *protocol.Error) {
	path, e := a.dockerSocket(serveService, false)
	if e != nil {
		return "", dockermode.EntranceState{}, e
	}
	serve, err := dockermode.Probe(ctx, path, "")
	if err == nil {
		var state dockermode.GatewayState
		if err = dockermode.Call(ctx, path, dockermode.Request{Op: "gateway", Wait: true}, &state); err == nil {
			if state.Entrance != nil {
				return serve.Project, *state.Entrance, nil
			}
			condition := state.Condition
			if condition == nil {
				condition = &dockermode.Condition{Code: "entrance_starting", Message: "The devtools service has not heard yet whether the shared HTTPS entrance serves this project.", Next: append(dockerGuide(serve.Project), "docker", "serve", "check")}
			}
			return "", dockermode.EntranceState{}, dockerConditionError(*condition, "")
		}
	}
	if refused := dockerRefused(serveService, err); refused != nil {
		return "", dockermode.EntranceState{}, refused
	}
	return "", dockermode.EntranceState{}, dockerUnavailable(serveService, nil)
}

// dockerCondition keeps the reason and the one command of an error.
func dockerCondition(e *protocol.Error) *dockermode.Condition {
	c := &dockermode.Condition{Code: e.Code, Message: e.Message, Next: []string{}}
	if remedies, ok := e.Details["remedies"].([]protocol.Remedy); ok && len(remedies) > 0 {
		c.Next = remedies[0].Argv
	}
	if reason, ok := e.Details["reason"].(string); ok {
		c.Code = reason
	}
	return c
}

// dockerView is `project status` in Docker mode: the control service's
// records and how the project is reached.
type dockerView struct {
	dockerctl.Status
	Ingress *dockermode.Ingress `json:"ingress,omitempty"`
}

// dockerRecords reads the records of a profile and, for the served
// checkout, its addresses. A running service that received an address the
// gateway no longer has is told to be replaced; the others need nothing.
func (a *App) dockerRecords(ctx context.Context, profile string, p *project.Context) (dockerView, *protocol.Error) {
	var view dockerView
	if e := a.callControl(ctx, profile, dockermode.Request{Op: "services"}, &view.Status); e != nil {
		return view, e
	}
	if p == nil {
		return view, nil
	}
	ingress, e := a.dockerAddresses(ctx, *p)
	view.Ingress = &ingress
	if e != nil {
		ingress.Condition = dockerCondition(e)
		return view, nil
	}
	urls := map[string]string{}
	for _, proxy := range ingress.Proxies {
		urls[proxy.Name] = proxy.URL
	}
	for i := range view.Services {
		s := &view.Services[i]
		command := dockerCommand(*p, *s)
		if s.Reason != "" || s.State != "running" || s.Kind != "" || command == "" {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(s.Delivered)) {
			if urls[name] != "" && urls[name] != s.Delivered[name] {
				s.Reason = "received " + s.Delivered[name] + " for proxy " + name + ", which is now " + urls[name]
				s.Next = append(append([]string{}, dockerGuide(view.Project)...), "project", "up", command)
				if s.Values != nil {
					s.Next = append(s.Next, s.Values.Args...)
				}
				break
			}
		}
	}
	return view, nil
}

// dockerGateway is the HTTPS gateway inside the devtools service. It serves
// the project as devtools.toml and the alias are now; a listener port change
// needs a new container anyway, because Compose publishes it.
type dockerGateway struct {
	app  *App
	base dockermode.Status
	log  func(string)

	mu        sync.Mutex
	port      int
	failure   *dockermode.Condition
	published *dockerctl.Published
	// lookup is the ingress service and port published was found for.
	lookup  project.Ingress
	current *gatewayRead
	// entered is the last answer about the shared entrance; nil before the
	// first and for a project that does not share.
	entered *gatewayEntrance
}

// gatewayEntrance is one answer about the shared entrance.
type gatewayEntrance struct {
	// key is the registration it answers.
	key          string
	at           time.Time
	state        dockermode.EntranceState
	certificates map[string]tls.Certificate
}

// entranceKey names what a project registers with the entrance. The port is
// the one the gateway listens on, which only a new container changes.
func entranceKey(r *gatewayRead) string {
	return strings.Join(append(r.ingress.Served(), ingressSettings(r.project).Service), "\n")
}

// entrance is the answer that holds for what the project registers now. The
// caller holds mu.
func (g *dockerGateway) entrance(r *gatewayRead) *gatewayEntrance {
	if r.failure != nil || !ingressSettings(r.project).Shared || g.entered == nil || g.entered.key != entranceKey(r) {
		return nil
	}
	return g.entered
}

type gatewayRead struct {
	at      time.Time
	project project.Context
	ingress dockermode.Ingress
	starts  map[string]string
	failure *protocol.Error
}

// gatewayReuse is how long one read of devtools.toml and the alias serves
// the many requests of a page load.
const gatewayReuse = 500 * time.Millisecond

func (g *dockerGateway) read(ctx context.Context) *gatewayRead {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.current != nil && time.Since(g.current.at) < gatewayReuse {
		return g.current
	}
	r := &gatewayRead{}
	r.project, r.failure = g.app.resolveLifecycleProject(g.base.Directory)
	if r.failure == nil {
		var alias string
		var created bool
		if alias, created, r.failure = g.app.dockerAlias(ctx, r.project, g.base.Project); r.failure == nil {
			if created {
				g.log("this project is named " + alias + "; to change it: " + strings.Join(dockerGuide(g.base.Project), " ") + " instance name NAME")
			}
			var condition *dockermode.Condition
			if r.ingress, condition = dockermode.Hosts(r.project, alias, g.base.Project, dockerGuide(g.base.Project)); condition != nil {
				r.failure = dockerConditionError(*condition, "")
			}
		}
	}
	if r.failure != nil && ctx.Err() != nil {
		// A visitor who left says nothing about the project.
		return r
	}
	if settings := ingressSettings(r.project); r.failure == nil {
		known := g.published != nil && settings.Service == g.lookup.Service && settings.Port == g.lookup.Port
		if known {
			r.ingress.Publish(g.published.Port, g.published.Loopback)
		}
		if entered := g.entrance(r); entered != nil && entered.state.Condition == nil {
			// The entrance is on loopback; the project's own port may not be.
			r.ingress.Publish(entrance.HostPort, !known || g.published.Loopback)
			r.ingress.Shared = true
		}
	}
	r.starts = composeadapter.Targets(r.project)
	r.at = time.Now()
	g.current = r
	return r
}

func (g *dockerGateway) view(ctx context.Context) (proxy.GatewayView, *protocol.Error) {
	r := g.read(ctx)
	if r.failure != nil {
		return proxy.GatewayView{}, r.failure
	}
	view := proxy.GatewayView{DashboardHost: r.ingress.DashboardHost, Local: r.ingress.Local}
	for _, p := range r.ingress.Proxies {
		start := []string{"docker", "compose", "-p", g.base.Project, "up", "-d", p.Service}
		if command, ok := r.starts[p.Service]; ok {
			start = append(dockerGuide(g.base.Project), "project", "up", command)
		}
		view.Routes = append(view.Routes, proxy.GatewayRoute{Name: p.Name, Host: p.Host, Service: p.Service, Port: p.Port, HostPolicy: p.HostPolicy, Start: start})
	}
	return view, nil
}

func (g *dockerGateway) recreate() []string {
	return []string{"docker", "compose", "-p", g.base.Project, "up", "-d", "--wait", "--force-recreate", serveService.compose}
}

// state answers the readiness check: whether the gateway listens and can
// name its routes. A gateway the host does not publish is still ready; the
// commands that need an address say how to publish it.
func (g *dockerGateway) state(ctx context.Context) *dockermode.Condition {
	r := g.read(ctx)
	if r.failure != nil {
		return dockerCondition(r.failure)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	check := append(dockerGuide(g.base.Project), "docker", "serve", "check")
	switch wanted := ingressSettings(r.project).Port; {
	case g.failure != nil:
		return g.failure
	case g.port == 0:
		return &dockermode.Condition{Code: "gateway_starting", Message: "The HTTPS gateway is starting.", Next: check}
	case g.port != wanted:
		return &dockermode.Condition{Code: "gateway_port_changed", Message: fmt.Sprintf("[ingress] port is now %d, but the gateway listens on %d; publish %d in the devtools service's ports, then recreate it.", wanted, g.port, wanted), Detected: strconv.Itoa(g.port), Next: g.recreate()}
	case ingressSettings(r.project).Shared && g.entrance(r) == nil:
		return &dockermode.Condition{Code: "gateway_starting", Message: "The HTTPS gateway is joining the shared entrance.", Next: check}
	}
	return nil
}

func (g *dockerGateway) handle(ctx context.Context, r dockermode.Request) (any, error) {
	if r.Op != "gateway" {
		return nil, &dockermode.Failure{Code: "invalid_request", Message: "the devtools service answers only the gateway operation"}
	}
	if r.Wait {
		// The caller read the configuration as it is now, and names hosts
		// that must be registered by the time it does.
		g.mu.Lock()
		g.current = nil
		g.mu.Unlock()
	}
	for deadline := time.Now().Add(dockermode.StatusTimeout); ; pause(ctx, 100*time.Millisecond) {
		state := dockermode.GatewayState{Condition: g.state(ctx)}
		current := g.read(ctx)
		g.mu.Lock()
		if entered := g.entrance(current); entered != nil {
			state.Entrance = &entered.state
		}
		g.mu.Unlock()
		if !r.Wait || state.Entrance != nil || current.failure != nil || ctx.Err() != nil || time.Now().After(deadline) {
			return state, nil
		}
	}
}

// run serves the gateway until ctx ends. A condition that stops it from
// starting, such as an unreadable devtools.toml, is tried again.
func (g *dockerGateway) run(ctx context.Context) {
	last := ""
	for {
		err := g.serve(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			g.mu.Lock()
			g.port, g.failure = 0, &dockermode.Condition{Code: "gateway_failed", Message: "The HTTPS gateway cannot run: " + err.Error(), Next: g.recreate()}
			g.mu.Unlock()
			if err.Error() != last {
				last = err.Error()
				g.log("the HTTPS gateway cannot run: " + last)
			}
		}
		pause(ctx, time.Second)
	}
}

func pause(ctx context.Context, wait time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(wait):
	}
}

func (g *dockerGateway) serve(ctx context.Context) error {
	r := g.read(ctx)
	if r.failure != nil {
		// The readiness check reports it from the same read.
		return nil
	}
	dirs, err := g.app.currentPaths()
	if err != nil {
		return err
	}
	profiles, e := g.app.dataDirectory()
	if e != nil {
		return e
	}
	data := filepath.Dir(profiles)
	authority, _, e := (ca.Store{Data: data}).Init(ctx)
	if e != nil {
		return e
	}
	port := ingressSettings(r.project).Port
	listener, err := ports.ListenTCP(ctx, "tcp", net4Any(port))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	// The dashboard and follow use the App, so neither may outlive this call.
	var using sync.WaitGroup
	defer func() {
		cancel()
		using.Wait()
	}()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		_ = listener.Close()
		return err
	}
	gateway := &proxy.Gateway{View: g.view, Authority: authority, Shared: g.sharedCertificate, Guide: dockerGuide(g.base.Project)}
	server := gateway.Server()
	// Browsers that do not trust the CA yet fail the handshake; that is not
	// a failure of the service.
	server.ErrorLog = log.New(io.Discard, "", 0)
	defer server.Close()
	contracts := g.app.DashboardContracts()
	contracts.Docker = func(ctx context.Context, profile string) (any, *protocol.Error) {
		// A hung engine must not hold the whole process page.
		ctx, cancel := context.WithTimeout(ctx, dockermode.StatusTimeout)
		defer cancel()
		// Addresses belong to the checkout this service serves.
		var served *project.Context
		if r := g.read(ctx); r.failure == nil && (profile == "" || r.project.Profile == profile) {
			served = &r.project
		}
		view, e := g.app.dockerRecords(ctx, profile, served)
		if e != nil {
			return nil, e
		}
		return view, nil
	}
	contracts.Guide = strings.Join(dockerGuide(g.base.Project), " ")
	origin := func() string { return g.read(ctx).ingress.Dashboard }
	ready, ended := make(chan struct{}), make(chan error, 2)
	using.Go(func() {
		ended <- dashboard.ServeGateway(ctx, dirs.Cache, filepath.Join(data, "tasks"), origin, func(h http.Handler) {
			gateway.Dashboard = h
			close(ready)
		}, contracts)
	})
	select {
	case <-ready:
	case err := <-ended:
		_ = listener.Close()
		if err == nil {
			err = errors.New("the dashboard stopped")
		}
		return err
	}
	go func() { ended <- server.ServeTLS(listener, "", "") }()
	g.mu.Lock()
	g.port, g.failure, g.entered = port, nil, nil
	g.mu.Unlock()
	using.Go(func() { g.follow(ctx) })
	using.Go(func() { g.join(ctx, port, key) })
	select {
	case <-ctx.Done():
		return nil
	case err := <-ended:
		if err == nil {
			err = errors.New("the dashboard stopped")
		}
		return err
	}
}

func net4Any(port int) string { return "0.0.0.0:" + strconv.Itoa(port) }

// follow finds the host port Compose published. It stays the same while this
// container runs, so it is looked up again only when [ingress] changes.
func (g *dockerGateway) follow(ctx context.Context) {
	last, wait := "", time.Second
	for ; ctx.Err() == nil; pause(ctx, wait) {
		wait = time.Second
		r := g.read(ctx)
		if r.failure != nil {
			continue
		}
		settings := ingressSettings(r.project)
		g.mu.Lock()
		known := g.published != nil && settings.Service == g.lookup.Service && settings.Port == g.lookup.Port
		g.mu.Unlock()
		if known {
			wait = 5 * time.Second
			continue
		}
		var published dockerctl.Published
		line := ""
		if e := g.app.callControl(ctx, r.project.Profile, dockermode.Request{Op: "published", Service: settings.Service, Port: settings.Port}, &published); e != nil {
			if dockerCondition(e).Code != "gateway_unpublished" {
				// The control service is not ready yet, or says why itself.
				continue
			}
			line = e.Message + " Next: " + strings.Join(dockerCondition(e).Next, " ")
		} else {
			g.mu.Lock()
			g.published, g.lookup, g.current = &published, settings, nil
			g.mu.Unlock()
			line = g.dashboardLine(ctx)
		}
		// A shared project needs no port of its own; join says where it is.
		if line != last && !settings.Shared {
			last = line
			g.log(line)
		}
	}
}

func (g *dockerGateway) dashboardLine(ctx context.Context) string {
	address := g.read(ctx).ingress.Dashboard
	if address == "" {
		return "the dashboard has no address yet"
	}
	return "dashboard at " + address + "; for a login link: " + strings.Join(dockerGuide(g.base.Project), " ") + " dashboard"
}

const (
	// entranceFollow is how often a project makes sure that the entrance
	// still runs and serves it, entranceRetry how often it tries again when
	// the entrance cannot start.
	entranceFollow = 5 * time.Second
	entranceRetry  = 30 * time.Second
)

// join keeps a project that shares the entrance registered with it, and
// takes a project that no longer does off it. The gateway's key stays here.
func (g *dockerGateway) join(ctx context.Context, port int, key *ecdsa.PrivateKey) {
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		g.log("cannot join the shared entrance: " + err.Error())
		return
	}
	last, left := "", false
	for ; ctx.Err() == nil; pause(ctx, time.Second) {
		r := g.read(ctx)
		if r.failure != nil {
			continue
		}
		settings := ingressSettings(r.project)
		request := dockermode.Request{Op: "enter", Service: settings.Service, Port: port}
		if !settings.Shared {
			if !left {
				// The last answer no longer holds, also when the project
				// shares again with the same hosts.
				g.mu.Lock()
				g.entered, g.current = nil, nil
				g.mu.Unlock()
				left = g.app.callControl(ctx, r.project.Profile, request, &dockerctl.Entrance{}) == nil
				last = ""
			}
			continue
		}
		left = false
		g.mu.Lock()
		held := g.entrance(r)
		g.mu.Unlock()
		if held != nil {
			wait := entranceFollow
			if held.state.Condition != nil {
				wait = entranceRetry
			}
			if time.Since(held.at) < wait {
				continue
			}
		}
		request.Hosts, request.PublicKey = r.ingress.Served(), public
		answer := &gatewayEntrance{key: entranceKey(r)}
		var entered dockerctl.Entrance
		if e := g.app.callControl(ctx, r.project.Profile, request, &entered); e != nil {
			answer.state.Condition = dockerCondition(e)
			code := answer.state.Condition.Code
			if about := strings.HasPrefix(code, "entrance_") || strings.HasPrefix(code, "gateway_"); !about && (held != nil || code == "not_serving" || ctx.Err() != nil) {
				// The control service or the engine does not answer, which
				// says nothing about an entrance that served until now.
				continue
			}
		} else {
			answer.state.Authority = entered.Authority
			answer.certificates = map[string]tls.Certificate{}
			for host, der := range entered.Certificates {
				if leaf, err := x509.ParseCertificate(der); err == nil {
					answer.certificates[host] = tls.Certificate{Certificate: [][]byte{der, entered.Authority}, PrivateKey: key, Leaf: leaf}
				}
			}
		}
		answer.at = time.Now()
		g.mu.Lock()
		g.entered, g.current = answer, nil
		g.mu.Unlock()
		line := g.dashboardLine(ctx)
		if c := answer.state.Condition; c != nil {
			line = c.Message + " " + strings.ToUpper(line[:1]) + line[1:]
		}
		if line != last {
			last = line
			g.log(line)
		}
	}
}

// sharedCertificate is the certificate the shared authority signed for a
// host, or nil when the project's own authority signs it.
func (g *dockerGateway) sharedCertificate(ctx context.Context, host string) *tls.Certificate {
	r := g.read(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	// Hosts that stay keep their certificates while a changed list of hosts
	// is registered.
	if r.failure == nil && ingressSettings(r.project).Shared && g.entered != nil {
		if certificate, ok := g.entered.certificates[host]; ok && time.Now().Before(certificate.Leaf.NotAfter) {
			return &certificate
		}
	}
	return nil
}

// dockerDashboard answers `dashboard` in Docker mode, where the devtools
// service itself serves the dashboard for as long as it runs.
func (a *App) dockerDashboard(ctx context.Context, action, profile string) (any, *protocol.Error) {
	dirs, err := a.currentPaths()
	if err != nil {
		return nil, argumentError("Cannot resolve user directories.", "")
	}
	switch action {
	case "status":
		result, e := dashboard.Status(ctx, dirs.Cache)
		if e != nil {
			return nil, e
		}
		return map[string]any{"item": result}, nil
	case "stop":
		return nil, protocol.NewError("docker_mode_unavailable", "The dashboard runs inside the devtools service; stop that service from the host.", 3, map[string]any{"reason": "docker_mode", "remedies": []protocol.Remedy{protocol.Action{Argv: []string{"docker", "compose", "stop", serveService.compose}, Message: "Stop the devtools service.", Effect: "system_write", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})}})
	}
	p, e := a.resolveLifecycleProject(".")
	if e != nil {
		return nil, e
	}
	ingress, e := a.dockerAddresses(ctx, p)
	if e != nil {
		return nil, e
	}
	if profile == "" {
		profile = a.profileNamesForDisplay().Resolve(p.Profile).Name
	}
	link, ok := dashboard.Link(ctx, dirs.Cache, ingress.Dashboard, profile)
	if !ok {
		return nil, dockerUnavailable(serveService, nil)
	}
	return map[string]any{"item": link, "changed": true}, nil
}
