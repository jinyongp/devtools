package cli

import (
	"context"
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
	var published dockerctl.Published
	e := a.callControl(ctx, p.Profile, dockermode.Request{Op: "published", Service: settings.Service, Port: settings.Port}, &published, func(compose string, _ *dockermode.Request) *protocol.Error {
		alias, _, e := a.dockerAlias(ctx, p, compose)
		if e != nil {
			return e
		}
		var condition *dockermode.Condition
		if out, condition = dockermode.Hosts(p, alias, compose, dockerGuide(compose)); condition != nil {
			return dockerConditionError(*condition, "")
		}
		return nil
	})
	if e != nil {
		return out, e
	}
	out.Publish(published.Port, published.Loopback)
	return out, nil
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
	if settings := ingressSettings(r.project); r.failure == nil && g.published != nil && settings.Service == g.lookup.Service && settings.Port == g.lookup.Port {
		r.ingress.Publish(g.published.Port, g.published.Loopback)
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
	}
	return nil
}

func (g *dockerGateway) handle(ctx context.Context, r dockermode.Request) (any, error) {
	if r.Op != "gateway" {
		return nil, &dockermode.Failure{Code: "invalid_request", Message: "the devtools service answers only the gateway operation"}
	}
	return map[string]any{"condition": g.state(ctx)}, nil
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
	gateway := &proxy.Gateway{View: g.view, Authority: authority, Guide: dockerGuide(g.base.Project)}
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
	g.port, g.failure = port, nil
	g.mu.Unlock()
	using.Go(func() { g.follow(ctx) })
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
			line = "dashboard at " + g.read(ctx).ingress.Dashboard + "; for a login link: " + strings.Join(dockerGuide(g.base.Project), " ") + " dashboard"
		}
		if line != last {
			last = line
			g.log(line)
		}
	}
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
