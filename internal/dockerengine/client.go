// Package dockerengine is the small part of the Docker Engine API that the
// Docker mode controller uses. Every call names an exact object ID or name;
// nothing here searches by Compose project alone.
package dockerengine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// APIVersion is the Engine API version every request asks for: the lowest
// version Docker mode accepts, so behavior does not drift with newer engines.
const APIVersion = "1.48"

// Client talks to one engine over its Unix socket.
type Client struct {
	http   *http.Client
	socket string
}

func New(socket string) *Client {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", socket)
	}}
	return &Client{http: &http.Client{Transport: transport}, socket: socket}
}

// Error is an Engine API error response.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("engine answered %d: %s", e.Status, e.Message) }

// IsNotFound reports an object the engine does not have.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// IsConflict reports a name already in use or an object in use.
func IsConflict(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusConflict
}

func (c *Client) request(ctx context.Context, method, path string, query url.Values, body io.Reader, contentType string) (*http.Response, error) {
	target := "http://engine/v" + APIVersion + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 400 {
		defer response.Body.Close()
		var message struct {
			Message string `json:"message"`
		}
		data, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		if json.Unmarshal(data, &message) != nil || message.Message == "" {
			message.Message = strings.TrimSpace(string(data))
		}
		if message.Message == "" {
			// A HEAD answer carries no body.
			message.Message = method + " " + path + ": " + http.StatusText(response.StatusCode)
		}
		return nil, &Error{Status: response.StatusCode, Message: message.Message}
	}
	return response, nil
}

func (c *Client) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	contentType := ""
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(data), "application/json"
	}
	response, err := c.request(ctx, method, path, query, body, contentType)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
		return nil
	}
	return json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(out)
}

// labelFilter matches every label; an empty value matches any value.
func labelFilter(labels map[string]string) url.Values {
	var list []string
	for key, value := range labels {
		if value == "" {
			list = append(list, key)
		} else {
			list = append(list, key+"="+value)
		}
	}
	filters, _ := json.Marshal(map[string][]string{"label": list})
	return url.Values{"filters": {string(filters)}}
}

// Image is what the controller pins from an image, and the defaults a
// container of it runs with.
type Image struct {
	ID           string `json:"Id"`
	Os           string `json:"Os"`
	Architecture string `json:"Architecture"`
	Variant      string `json:"Variant"`
	Config       struct {
		Entrypoint []string `json:"Entrypoint"`
		Cmd        []string `json:"Cmd"`
		User       string   `json:"User"`
		Env        []string `json:"Env"`
	} `json:"Config"`
}

// Platform is os/arch[/variant].
func (i Image) Platform() string {
	platform := i.Os + "/" + i.Architecture
	if i.Variant != "" {
		platform += "/" + i.Variant
	}
	return platform
}

func (c *Client) InspectImage(ctx context.Context, ref string) (Image, error) {
	var image Image
	err := c.call(ctx, http.MethodGet, "/images/"+url.PathEscape(ref)+"/json", nil, nil, &image)
	return image, err
}

// ContainerConfig is the create request. Only the fields Docker mode sets
// are listed; the engine fills the rest with its defaults.
type ContainerConfig struct {
	Image string `json:"Image"`
	// Entrypoint is left out when nil; empty clears the image's own.
	Entrypoint []string          `json:"Entrypoint,omitzero"`
	Cmd        []string          `json:"Cmd,omitempty"`
	WorkingDir string            `json:"WorkingDir,omitempty"`
	User       string            `json:"User,omitempty"`
	Env        []string          `json:"Env,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
	// ExposedPorts must name every port HostConfig publishes.
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	Healthcheck  *Healthcheck        `json:"Healthcheck,omitempty"`
	HostConfig   HostConfig          `json:"HostConfig"`
	Networking   *Networking         `json:"NetworkingConfig,omitempty"`
	AttachStdout bool                `json:"AttachStdout"`
	AttachStderr bool                `json:"AttachStderr"`
	// OpenStdin with StdinOnce gives each start one stdin that ends when the
	// attached client closes it; the launcher reads its input from there.
	AttachStdin bool `json:"AttachStdin,omitempty"`
	OpenStdin   bool `json:"OpenStdin,omitempty"`
	StdinOnce   bool `json:"StdinOnce,omitempty"`
	// StopSignal and StopTimeout, in seconds, also apply to `docker stop`.
	StopSignal  string `json:"StopSignal,omitempty"`
	StopTimeout *int   `json:"StopTimeout,omitempty"`
}

type Healthcheck struct {
	Test          []string `json:"Test,omitempty"`
	Interval      int64    `json:"Interval,omitempty"`
	Timeout       int64    `json:"Timeout,omitempty"`
	StartPeriod   int64    `json:"StartPeriod,omitempty"`
	StartInterval int64    `json:"StartInterval,omitempty"`
	Retries       int      `json:"Retries,omitempty"`
}

type HostConfig struct {
	// AutoRemove removes the container when it ends or cannot start.
	AutoRemove bool `json:"AutoRemove,omitempty"`
	// PortBindings publishes "8443/tcp" at host addresses.
	PortBindings      map[string][]PortBinding `json:"PortBindings,omitempty"`
	Mounts            []Mount                  `json:"Mounts,omitempty"`
	NetworkMode       string                   `json:"NetworkMode,omitempty"`
	Init              *bool                    `json:"Init,omitempty"`
	RestartPolicy     *RestartPolicy           `json:"RestartPolicy,omitempty"`
	Memory            int64                    `json:"Memory,omitempty"`
	MemorySwap        int64                    `json:"MemorySwap,omitempty"`
	MemoryReservation int64                    `json:"MemoryReservation,omitempty"`
	NanoCPUs          int64                    `json:"NanoCpus,omitempty"`
	PidsLimit         int64                    `json:"PidsLimit,omitempty"`
	ShmSize           int64                    `json:"ShmSize,omitempty"`
	Ulimits           []Ulimit                 `json:"Ulimits,omitempty"`
	ReadonlyRootfs    bool                     `json:"ReadonlyRootfs,omitempty"`
	Tmpfs             map[string]string        `json:"Tmpfs,omitempty"`
	CapAdd            []string                 `json:"CapAdd,omitempty"`
	CapDrop           []string                 `json:"CapDrop,omitempty"`
	SecurityOpt       []string                 `json:"SecurityOpt,omitempty"`
	ExtraHosts        []string                 `json:"ExtraHosts,omitempty"`
	LogConfig         *LogConfig               `json:"LogConfig,omitempty"`
}

type PortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type RestartPolicy struct {
	Name              string `json:"Name"`
	MaximumRetryCount int    `json:"MaximumRetryCount,omitempty"`
}

type Ulimit struct {
	Name string `json:"Name"`
	Soft int64  `json:"Soft"`
	Hard int64  `json:"Hard"`
}

type LogConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config,omitempty"`
}

type Mount struct {
	Type          string         `json:"Type"`
	Source        string         `json:"Source,omitempty"`
	Target        string         `json:"Target"`
	ReadOnly      bool           `json:"ReadOnly,omitempty"`
	BindOptions   *BindOptions   `json:"BindOptions,omitempty"`
	VolumeOptions *VolumeOptions `json:"VolumeOptions,omitempty"`
	TmpfsOptions  *TmpfsOptions  `json:"TmpfsOptions,omitempty"`
}

type BindOptions struct {
	CreateMountpoint bool `json:"CreateMountpoint,omitempty"`
}

type VolumeOptions struct {
	NoCopy bool `json:"NoCopy,omitempty"`
}

type TmpfsOptions struct {
	Mode int `json:"Mode,omitempty"`
}

type Networking struct {
	Endpoints map[string]Endpoint `json:"EndpointsConfig"`
}

type Endpoint struct {
	Aliases []string `json:"Aliases,omitempty"`
	// GwPriority keeps the default route, and with it the published ports,
	// on the network with the highest one.
	GwPriority int `json:"GwPriority,omitempty"`
}

// CreateContainer creates a container with an exact name. A name already in
// use is a conflict; the caller decides whether that container is its own.
func (c *Client) CreateContainer(ctx context.Context, name string, config ContainerConfig) (string, error) {
	var created struct {
		ID string `json:"Id"`
	}
	err := c.call(ctx, http.MethodPost, "/containers/create", url.Values{"name": {name}}, config, &created)
	return created.ID, err
}

// Container is the observed state of one container.
type Container struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	Image string `json:"Image"`
	// RestartCount is how often its restart policy started it again.
	RestartCount int `json:"RestartCount"`
	State        struct {
		Status string `json:"Status"`
		// Running stays set while Restarting waits to start it again.
		Running    bool   `json:"Running"`
		Restarting bool   `json:"Restarting"`
		OOMKilled  bool   `json:"OOMKilled"`
		ExitCode   int    `json:"ExitCode"`
		Error      string `json:"Error"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
		Health     *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		Mounts []Mount  `json:"Mounts"`
		Binds  []string `json:"Binds"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
	} `json:"Mounts"`
	NetworkSettings struct {
		Networks map[string]struct {
			NetworkID string   `json:"NetworkID"`
			IPAddress string   `json:"IPAddress"`
			Aliases   []string `json:"Aliases"`
			DNSNames  []string `json:"DNSNames"`
		} `json:"Networks"`
		// Ports maps "8443/tcp" to the host addresses that reach it.
		Ports map[string][]PortBinding `json:"Ports"`
	} `json:"NetworkSettings"`
}

// BindSource is the host path bound at target, as the client that created
// the container gave it. The engine's own view of it may name a path only its
// virtual machine has, so that is the fallback.
func (c Container) BindSource(target string) string {
	for _, m := range c.HostConfig.Mounts {
		if m.Type == "bind" && m.Target == target {
			return m.Source
		}
	}
	for _, bind := range c.HostConfig.Binds {
		// SOURCE:TARGET[:OPTIONS], where a Windows source has a colon itself.
		if at := strings.LastIndex(bind, ":"+target); at > 0 && (at+1+len(target) == len(bind) || bind[at+1+len(target)] == ':') {
			return bind[:at]
		}
	}
	for _, m := range c.Mounts {
		if m.Type == "bind" && m.Destination == target {
			return m.Source
		}
	}
	return ""
}

// Started reports when the engine last started the container; zero when it
// never started.
func (c Container) Started() time.Time {
	t, err := time.Parse(time.RFC3339Nano, c.State.StartedAt)
	if err != nil || t.Year() < 2000 {
		return time.Time{}
	}
	return t
}

// Up reports a container whose process runs now, not one its restart policy
// is about to start again.
func (c Container) Up() bool { return c.State.Running && !c.State.Restarting }

// Exit says how the container's process last ended.
func (c Container) Exit() string {
	if c.State.OOMKilled {
		return fmt.Sprintf("ran out of its memory limit and exited with code %d", c.State.ExitCode)
	}
	return fmt.Sprintf("exited with code %d", c.State.ExitCode)
}

// Health is the healthcheck status, or "" without a healthcheck.
func (c Container) Health() string {
	if c.State.Health == nil {
		return ""
	}
	return c.State.Health.Status
}

func (c *Client) InspectContainer(ctx context.Context, idOrName string) (Container, error) {
	var container Container
	err := c.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(idOrName)+"/json", nil, nil, &container)
	return container, err
}

// ContainerSummary is one row of a container listing.
type ContainerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

// ListContainers lists every container, running or not, carrying all labels.
func (c *Client) ListContainers(ctx context.Context, labels map[string]string) ([]ContainerSummary, error) {
	query := labelFilter(labels)
	query.Set("all", "1")
	var list []ContainerSummary
	err := c.call(ctx, http.MethodGet, "/containers/json", query, nil, &list)
	return list, err
}

func (c *Client) StartContainer(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

// StopContainer stops the container, waiting up to timeout before killing it.
func (c *Client) StopContainer(ctx context.Context, id string, timeout time.Duration) error {
	return c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/stop", url.Values{"t": {strconv.Itoa(int(timeout.Seconds()))}}, nil, nil)
}

// WaitContainer blocks until the container is not running and returns its
// exit code.
func (c *Client) WaitContainer(ctx context.Context, id string) (int, error) {
	var result struct {
		StatusCode int `json:"StatusCode"`
		Error      *struct {
			Message string `json:"Message"`
		} `json:"Error"`
	}
	if err := c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/wait", url.Values{"condition": {"not-running"}}, nil, &result); err != nil {
		return 0, err
	}
	if result.Error != nil && result.Error.Message != "" {
		return result.StatusCode, errors.New(result.Error.Message)
	}
	return result.StatusCode, nil
}

// RemoveContainer removes the container and its anonymous volumes. Named
// volumes stay.
func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), url.Values{"v": {"1"}, "force": {"1"}}, nil, nil)
}

// CopyTo extracts a tar archive into path inside the container, owned by the
// container user as Compose Watch copies files, or as the archive says when
// owned is set. On a created container whose path is a volume mount, the
// files land in the volume.
func (c *Client) CopyTo(ctx context.Context, id, path string, archive io.Reader, owned bool) error {
	query := url.Values{"path": {path}}
	if !owned {
		query.Set("copyUIDGID", "1")
	}
	response, err := c.request(ctx, http.MethodPut, "/containers/"+url.PathEscape(id)+"/archive", query, archive, "application/x-tar")
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, response.Body)
	return response.Body.Close()
}

// PathExists reports whether path exists in the container's filesystem.
func (c *Client) PathExists(ctx context.Context, id, path string) (bool, error) {
	response, err := c.request(ctx, http.MethodHead, "/containers/"+url.PathEscape(id)+"/archive", url.Values{"path": {path}}, nil, "")
	if IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_ = response.Body.Close()
	return true, nil
}

// Logs returns the container output without a TTY, demultiplexed. tail <= 0
// returns everything.
func (c *Client) Logs(ctx context.Context, id string, tail int, stdout, stderr io.Writer) error {
	query := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {"all"}}
	if tail > 0 {
		query.Set("tail", strconv.Itoa(tail))
	}
	response, err := c.request(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/logs", query, nil, "")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	return Demultiplex(response.Body, stdout, stderr)
}

// Demultiplex splits the Engine's 8-byte framed stream into stdout and
// stderr.
func Demultiplex(r io.Reader, stdout, stderr io.Writer) error {
	header := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, header); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		size := int64(binary.BigEndian.Uint32(header[4:]))
		target := stdout
		if header[0] == 2 {
			target = stderr
		}
		if _, err := io.CopyN(target, r, size); err != nil {
			return err
		}
	}
}

// Volume is one named volume.
type Volume struct {
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
}

// CreateVolume creates a volume. The engine returns an existing volume with
// the same name without error, so callers verify its labels.
func (c *Client) CreateVolume(ctx context.Context, name string, labels map[string]string) (Volume, error) {
	var volume Volume
	err := c.call(ctx, http.MethodPost, "/volumes/create", nil, map[string]any{"Name": name, "Labels": labels}, &volume)
	return volume, err
}

func (c *Client) InspectVolume(ctx context.Context, name string) (Volume, error) {
	var volume Volume
	err := c.call(ctx, http.MethodGet, "/volumes/"+url.PathEscape(name), nil, nil, &volume)
	return volume, err
}

func (c *Client) ListVolumes(ctx context.Context, labels map[string]string) ([]Volume, error) {
	var list struct {
		Volumes []Volume `json:"Volumes"`
	}
	err := c.call(ctx, http.MethodGet, "/volumes", labelFilter(labels), nil, &list)
	return list.Volumes, err
}

func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name), nil, nil, nil)
}

// Network is one network and the running containers attached to it.
type Network struct {
	ID         string            `json:"Id"`
	Name       string            `json:"Name"`
	Labels     map[string]string `json:"Labels"`
	Containers map[string]struct {
		Name string `json:"Name"`
	} `json:"Containers"`
}

// Unreachable reports an error that never reached the engine, such as a
// refused or dropped socket connection, as opposed to an engine answer.
func Unreachable(err error) bool {
	var e *Error
	return err != nil && !errors.As(err, &e) && !errors.Is(err, context.Canceled)
}

func (c *Client) InspectNetwork(ctx context.Context, name string) (Network, error) {
	var network Network
	err := c.call(ctx, http.MethodGet, "/networks/"+url.PathEscape(name), nil, nil, &network)
	return network, err
}

// ConnectNetwork attaches a container to one more network.
func (c *Client) ConnectNetwork(ctx context.Context, network, container string) error {
	return c.call(ctx, http.MethodPost, "/networks/"+url.PathEscape(network)+"/connect", nil, map[string]any{"Container": container}, nil)
}

// DisconnectNetwork detaches a container from a network.
func (c *Client) DisconnectNetwork(ctx context.Context, network, container string) error {
	return c.call(ctx, http.MethodPost, "/networks/"+url.PathEscape(network)+"/disconnect", nil, map[string]any{"Container": container, "Force": true}, nil)
}
