// Package entrance is the one HTTPS port that Docker mode projects of an
// engine share. It reads the host name a connection asks for and passes the
// connection on, still encrypted, to the gateway of the project that serves
// it. It also holds the authority browsers trust once for every project.
package entrance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/tasks"
)

const (
	// Container is the one entrance of an engine; its volume keeps the
	// authority when the container goes.
	Container = "devtools-entrance"
	Volume    = "devtools-entrance"
	// HostPort is where browsers reach it, Port where it listens.
	HostPort = 443
	Port     = 8443
	// Contract is what `docker entrance register` accepts and answers. A
	// project replaces an entrance with a lower one, so each contract also
	// answers the calls of those before it.
	Contract = 1
)

// Localhost reports a host the shared authority may vouch for.
func Localhost(host string) bool { return strings.HasSuffix(host, ".localhost") }

// Registration is one project's gateway and the hosts it serves.
type Registration struct {
	Project string `json:"project"`
	// Upstream is the address of the gateway on a network that the
	// entrance joined.
	Upstream netip.AddrPort `json:"upstream"`
	Hosts    []string       `json:"hosts"`
}

// Store keeps the registrations for the serving process, which another
// process writes.
type Store struct {
	Root string
	// Alive reports whether a gateway accepts connections; nil dials it.
	Alive func(netip.AddrPort) bool
}

// TakenError reports a host that a running project already serves.
type TakenError struct{ Host, Project string }

func (e *TakenError) Error() string {
	return fmt.Sprintf("The running Compose project %s already serves %s.", e.Project, e.Host)
}

func (s Store) alive(address netip.AddrPort) bool {
	if s.Alive != nil {
		return s.Alive(address)
	}
	conn, err := net.DialTimeout("tcp", address.String(), time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (s Store) path(project string) string {
	sum := sha256.Sum256([]byte(project))
	return filepath.Join(s.Root, hex.EncodeToString(sum[:12])+".json")
}

// List returns the registrations. One that cannot be read is left out: its
// project writes it again.
func (s Store) List() ([]Registration, error) {
	entries, err := os.ReadDir(s.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Registration
	for _, entry := range entries {
		var r Registration
		if strings.HasSuffix(entry.Name(), ".json") && tasks.ReadPrivate(filepath.Join(s.Root, entry.Name()), &r) == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// Register replaces the registration of a project. A host stays with the
// project that serves it now; one that stopped gives its hosts up.
func (s Store) Register(ctx context.Context, r Registration) error {
	if r.Project == "" || !r.Upstream.IsValid() || r.Upstream.Port() == 0 || len(r.Hosts) == 0 {
		return errors.New("a registration names a project, its gateway and at least one host")
	}
	for _, host := range r.Hosts {
		if !network.ValidHost(host) {
			return fmt.Errorf("%q is not a host name", host)
		}
	}
	if err := tasks.PrivateDir(s.Root); err != nil {
		return err
	}
	unlock, err := tasks.Lock(ctx, filepath.Join(s.Root, "routes.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	others, err := s.List()
	if err != nil {
		return err
	}
	var stopped []string
	for _, other := range others {
		if other.Project == r.Project {
			continue
		}
		if other.Upstream == r.Upstream {
			// The engine gave this gateway the address of one that is gone.
			stopped = append(stopped, other.Project)
			continue
		}
		shared := slices.IndexFunc(r.Hosts, func(host string) bool { return slices.Contains(other.Hosts, host) })
		if shared < 0 {
			continue
		}
		if s.alive(other.Upstream) {
			return &TakenError{Host: r.Hosts[shared], Project: other.Project}
		}
		stopped = append(stopped, other.Project)
	}
	for _, project := range stopped {
		if err := os.Remove(s.path(project)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return tasks.WritePrivate(s.path(r.Project), r)
}

// Server passes connections on by the host name they ask for.
type Server struct {
	Store Store
	// Idle is how long no registered gateway may answer before the entrance
	// ends; Check is how often it looks.
	Idle, Check time.Duration
}

const (
	helloTimeout = 5 * time.Second
	dialTimeout  = 5 * time.Second
	// maxHello bounds what a connection may send before it names a host.
	maxHello = 64 << 10
)

// Serve runs until ctx ends or no project uses the entrance, which returns
// nil.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	defer running.Wait()
	defer cancel()
	running.Go(func() {
		<-ctx.Done()
		_ = listener.Close()
	})
	running.Go(func() {
		s.watch(ctx)
		cancel()
	})
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var transient net.Error
			if errors.As(err, &transient) && transient.Timeout() {
				continue
			}
			return err
		}
		running.Go(func() { s.pass(ctx, conn) })
	}
}

// watch returns once no registered gateway answered for Idle.
func (s *Server) watch(ctx context.Context) {
	used := time.Now()
	ticker := time.NewTicker(s.Check)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// An unreadable store says nothing about the projects.
		list, err := s.Store.List()
		if err != nil || slices.ContainsFunc(list, func(r Registration) bool { return s.Store.alive(r.Upstream) }) {
			used = time.Now()
		}
		if time.Since(used) >= s.Idle {
			return
		}
	}
}

func (s *Server) upstream(host string) (netip.AddrPort, bool) {
	list, err := s.Store.List()
	if err != nil {
		return netip.AddrPort{}, false
	}
	for _, r := range list {
		if slices.Contains(r.Hosts, host) {
			return r.Upstream, true
		}
	}
	return netip.AddrPort{}, false
}

func (s *Server) pass(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(helloTimeout))
	host, hello, err := readHello(ctx, conn)
	if err != nil {
		return
	}
	address, ok := s.upstream(host)
	if !ok {
		return
	}
	dialer := net.Dialer{Timeout: dialTimeout}
	gateway, err := dialer.DialContext(ctx, "tcp", address.String())
	if err != nil {
		return
	}
	defer gateway.Close()
	stopGateway := context.AfterFunc(ctx, func() { _ = gateway.Close() })
	defer stopGateway()
	_ = conn.SetDeadline(time.Time{})
	if _, err := gateway.Write(hello); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		splice(gateway, conn)
	}()
	splice(conn, gateway)
	<-done
}

// splice copies until from ends, then tells to that nothing more comes. A
// broken connection ends both directions.
func splice(to, from net.Conn) {
	if _, err := io.Copy(to, from); err != nil {
		_ = to.Close()
		_ = from.Close()
		return
	}
	if half, ok := to.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
	}
}

var errHello = errors.New("the host name is known")

// readHello returns the host name a TLS client asks for and every byte read
// to learn it, for the gateway that answers the handshake.
func readHello(ctx context.Context, conn net.Conn) (string, []byte, error) {
	recorder := &recorder{Conn: conn, from: io.LimitReader(conn, maxHello)}
	host, named := "", false
	err := tls.Server(recorder, &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		host, named = strings.ToLower(hello.ServerName), true
		return nil, errHello
	}}).HandshakeContext(ctx)
	if !named || host == "" {
		return "", nil, fmt.Errorf("no host name: %w", err)
	}
	return host, recorder.read.Bytes(), nil
}

// recorder keeps what the handshake reads and swallows what it writes.
type recorder struct {
	net.Conn
	from io.Reader
	read bytes.Buffer
}

func (r *recorder) Read(p []byte) (int, error) {
	n, err := r.from.Read(p)
	r.read.Write(p[:n])
	return n, err
}

func (r *recorder) Write(p []byte) (int, error) { return len(p), nil }
func (r *recorder) Close() error                { return nil }
