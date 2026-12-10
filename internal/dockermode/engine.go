package dockermode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// EngineSocket is where docker-control mounts the host engine socket.
const EngineSocket = "/var/run/docker.sock"

// MinimumAPI is the lowest Engine API version Docker mode was verified on
// (Docker Engine 28.0.4). It is judged from what the engine reports, never
// from a product name.
const MinimumAPI = "1.48"

// Engine identifies the engine that scopes every Docker mode resource.
type Engine struct {
	ID         string `json:"id"`
	APIVersion string `json:"api_version"`
	Version    string `json:"version"`
}

// Condition is one broken condition: what failed, the value Devtools saw,
// and the single command that applies the fix.
type Condition struct {
	Code     string   `json:"code"`
	Message  string   `json:"message"`
	Detected string   `json:"detected,omitempty"`
	Next     []string `json:"next"`
}

// EngineClient talks to the Engine API over its Unix socket.
type EngineClient struct {
	Socket string
	http   *http.Client
}

func NewEngineClient(socket string) *EngineClient {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", socket)
	}}
	return &EngineClient{Socket: socket, http: &http.Client{Transport: transport, Timeout: 5 * time.Second}}
}

func (c *EngineClient) get(ctx context.Context, path string, v any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://engine"+path, nil)
	if err != nil {
		return err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("engine answered %s for %s", response.Status, path)
	}
	return json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(v)
}

// Inspect reads the engine identity and API version.
func (c *EngineClient) Inspect(ctx context.Context) (Engine, error) {
	var version struct {
		APIVersion string `json:"ApiVersion"`
		Version    string `json:"Version"`
	}
	if err := c.get(ctx, "/version", &version); err != nil {
		return Engine{}, err
	}
	var info struct {
		ID string `json:"ID"`
	}
	if err := c.get(ctx, "/info", &info); err != nil {
		return Engine{}, err
	}
	return Engine{ID: info.ID, APIVersion: version.APIVersion, Version: version.Version}, nil
}

// CheckEngine verifies the conditions the controller can observe: the socket
// is mounted, this process may open it, and the engine API is recent enough.
// recreate is the host command that applies a changed setting.
func CheckEngine(ctx context.Context, client *EngineClient, recreate []string) (Engine, *Condition) {
	info, err := os.Stat(client.Socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		// Binding a host path that does not exist leaves an empty directory.
		detected := "missing"
		if err == nil {
			detected = "not a socket (" + info.Mode().Type().String() + ")"
		}
		return Engine{}, &Condition{Code: "socket_missing", Message: fmt.Sprintf("No engine socket is mounted at %s; set DVT_DOCKER_SOCKET in .env to the host engine socket, then recreate docker-control.", client.Socket), Detected: detected, Next: recreate}
	}
	engine, err := client.Inspect(ctx)
	if err != nil {
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			group, ok := socketGroup(info)
			if ok {
				return Engine{}, &Condition{Code: "socket_group", Message: fmt.Sprintf("The engine socket belongs to group %d, which this process does not have (groups %s); set DVT_DOCKER_GID=%d in .env, then recreate docker-control.", group, processGroups(), group), Detected: strconv.Itoa(group), Next: recreate}
			}
			return Engine{}, &Condition{Code: "socket_group", Message: "This process may not open the engine socket; set DVT_DOCKER_GID in .env to the socket's group, then recreate docker-control.", Next: recreate}
		}
		return Engine{}, &Condition{Code: "engine_unreachable", Message: "The engine socket did not answer: " + oneLine(err.Error()) + "; check that the engine is running, then recreate docker-control.", Next: recreate}
	}
	if !apiAtLeast(engine.APIVersion, MinimumAPI) {
		return engine, &Condition{Code: "api_too_old", Message: fmt.Sprintf("The engine reports API %s; Docker mode needs %s or later. Update the engine, then recreate docker-control.", engine.APIVersion, MinimumAPI), Detected: engine.APIVersion, Next: recreate}
	}
	if engine.ID == "" {
		return engine, &Condition{Code: "engine_unreachable", Message: "The engine did not report an ID; check the engine, then recreate docker-control.", Next: recreate}
	}
	return engine, nil
}

func processGroups() string {
	groups, err := os.Getgroups()
	if err != nil || len(groups) == 0 {
		return "none"
	}
	parts := make([]string, len(groups))
	for i, g := range groups {
		parts[i] = strconv.Itoa(g)
	}
	return strings.Join(parts, ",")
}

// apiAtLeast compares dotted API versions numerically ("1.100" > "1.48").
func apiAtLeast(have, want string) bool {
	h, w := strings.Split(have, "."), strings.Split(want, ".")
	for i := 0; i < len(w); i++ {
		if i >= len(h) {
			return false
		}
		a, errA := strconv.Atoi(h[i])
		b, errB := strconv.Atoi(w[i])
		if errA != nil || errB != nil {
			return false
		}
		if a != b {
			return a > b
		}
	}
	return true
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
