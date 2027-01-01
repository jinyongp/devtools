package cli

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"time"

	"github.com/jinyongp/devtools/internal/ca"
	"github.com/jinyongp/devtools/internal/dockermode"
	"github.com/jinyongp/devtools/internal/entrance"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/protocol"
)

// The entrance ends once no project answered for a minute. The next project
// that needs one starts it again; its volume keeps the authority.
const (
	entranceIdle  = time.Minute
	entranceCheck = 5 * time.Second
)

func entranceFailure(code, message string) *protocol.Error {
	return protocol.NewError(code, message, 3, map[string]any{"reason": code})
}

// entranceStores are the registrations and the shared authority, which both
// live on the entrance's volume.
func (a *App) entranceStores() (entrance.Store, ca.Store, *protocol.Error) {
	profiles, e := a.dataDirectory()
	if e != nil {
		return entrance.Store{}, ca.Store{}, e
	}
	data := filepath.Join(filepath.Dir(profiles), "entrance")
	return entrance.Store{Root: filepath.Join(data, "routes")}, ca.Store{Data: data, Localhost: true}, nil
}

func (a *App) registerEntrance() {
	a.commands = append(a.commands,
		Command{Name: "docker entrance", Description: "Run the HTTPS entrance that Docker mode projects share, until none uses it. The docker-control service creates it.", Options: []Option{}, Output: func() map[string]any {
			return object(map[string]any{"stopped": map[string]any{"const": true}}, "stopped")
		}, Run: func(ctx context.Context, streams IO, _ Request) (any, *protocol.Error) {
			routes, _, e := a.entranceStores()
			if e != nil {
				return nil, e
			}
			address, err := publishedAddress(ctx)
			if err != nil {
				return nil, entranceFailure("entrance_failed", "The entrance has no network to listen on: "+err.Error())
			}
			listener, err := ports.ListenTCP(ctx, "tcp", netip.AddrPortFrom(address, entrance.Port).String())
			if err != nil {
				return nil, entranceFailure("entrance_failed", "The entrance cannot listen: "+err.Error())
			}
			_, _ = fmt.Fprintf(streams.Err, "devtools docker entrance: listening on %s\n", listener.Addr())
			server := entrance.Server{Store: routes, Idle: entranceIdle, Check: entranceCheck}
			if err := server.Serve(ctx, listener); err != nil {
				return nil, entranceFailure("entrance_failed", "The entrance stopped: "+err.Error())
			}
			return map[string]any{"stopped": true}, nil
		}},
		Command{Name: "docker entrance register", Description: "Register a project's gateway inside the running entrance and issue certificates for its .localhost hosts. The docker-control service runs it.", Options: []Option{
			{Name: "project", Required: true, MinLength: 1, MaxLength: 128, Pattern: composeProjectPattern, Description: "Compose project that serves the hosts."},
			{Name: "upstream", Required: true, MinLength: 1, Description: "Address and port of the project's gateway."},
			{Name: "public-key", Required: true, MinLength: 1, Description: "Base64 PKIX public key of the gateway; its private key stays there."},
			{Name: "host", Required: true, Repeatable: true, MinLength: 1, Description: "Host name to serve; repeat for each."},
		}, Output: func() map[string]any {
			return itemOutput(object(map[string]any{"authority": stringSchema(), "certificates": map[string]any{"type": "object", "additionalProperties": stringSchema()}}, "authority", "certificates"))
		}, Run: func(ctx context.Context, _ IO, r Request) (any, *protocol.Error) {
			invalid := func(field string) *protocol.Error {
				return entranceFailure("invalid_registration", "The registration has no usable "+field+".")
			}
			upstream, err := netip.ParseAddrPort(r.Options["upstream"])
			if err != nil {
				return nil, invalid("upstream")
			}
			encoded, err := base64.StdEncoding.DecodeString(r.Options["public-key"])
			if err != nil {
				return nil, invalid("public key")
			}
			public, err := x509.ParsePKIXPublicKey(encoded)
			if err != nil {
				return nil, invalid("public key")
			}
			routes, authorities, e := a.entranceStores()
			if e != nil {
				return nil, e
			}
			authority, _, e := authorities.Init(ctx)
			if e != nil {
				return nil, e
			}
			hosts := slices.Compact(slices.Sorted(slices.Values(r.ListOptions["host"])))
			certificates := map[string]string{}
			for _, host := range hosts {
				if !entrance.Localhost(host) {
					continue
				}
				leaf, e := authority.Sign(host, public, time.Now().UTC())
				if e != nil {
					return nil, e
				}
				certificates[host] = base64.StdEncoding.EncodeToString(leaf.Raw)
			}
			err = routes.Register(ctx, entrance.Registration{Project: r.Options["project"], Upstream: upstream, Hosts: hosts})
			var taken *entrance.TakenError
			if errors.As(err, &taken) {
				return nil, entranceFailure("entrance_host_taken", taken.Error())
			}
			if err != nil {
				return nil, entranceFailure("entrance_failed", "The entrance cannot record the project: "+err.Error())
			}
			return map[string]any{"item": map[string]any{"authority": base64.StdEncoding.EncodeToString(authority.Certificate.Raw), "certificates": certificates}}, nil
		}},
	)
}

// sharedAuthority is the public certificate of the shared authority when it
// signs host, or a host of the project without one, and nil when the
// project's own authority does.
func (a *App) sharedAuthority(ctx context.Context, host string) (*ca.Authority, *protocol.Error) {
	p, e := a.resolveLifecycleProject(".")
	if e != nil || !ingressSettings(p).Shared {
		// Exporting the project's own CA never needed a readable project.
		return nil, nil
	}
	if host != "" && !entrance.Localhost(host) {
		return nil, nil
	}
	if len(p.DockerProxies) == 0 {
		return nil, entranceFailure("entrance_unused", "This project uses the shared HTTPS entrance only once devtools.toml declares a Compose proxy; add one, then export its CA.")
	}
	compose, state, e := a.dockerEntrance(ctx)
	if e != nil {
		return nil, e
	}
	if state.Condition != nil {
		return nil, nil
	}
	if host == "" {
		alias, _, e := a.dockerAlias(ctx, p, compose)
		if e != nil {
			return nil, e
		}
		hosts, condition := dockermode.Hosts(p, alias, compose, dockerGuide(compose))
		if condition != nil {
			return nil, dockerConditionError(*condition, "")
		}
		if !slices.ContainsFunc(hosts.Served(), entrance.Localhost) {
			return nil, nil
		}
	}
	certificate, err := x509.ParseCertificate(state.Authority)
	if err != nil {
		return nil, entranceFailure("entrance_failed", "The shared HTTPS entrance returned an unreadable CA certificate.")
	}
	return &ca.Authority{Certificate: certificate}, nil
}

// publishedAddress is this container's address on the network the engine
// publishes its port through, the one with the default route. Listening
// there alone keeps the containers of one project from reaching another
// through the entrance. No packet is sent.
func publishedAddress(ctx context.Context) (netip.Addr, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "udp4", "192.0.2.1:9")
	if err != nil {
		return netip.Addr{}, err
	}
	defer conn.Close()
	local, err := netip.ParseAddrPort(conn.LocalAddr().String())
	return local.Addr(), err
}
