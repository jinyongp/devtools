// Package composeadapter reads the Compose model through the pinned Compose
// CLI and translates the services that devtools.toml selects into Devtools
// execution specs. It never links a Compose library, so the controller
// interprets files exactly as the host Compose does.
package composeadapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jinyongp/devtools/internal/dockerspec"
	"github.com/jinyongp/devtools/internal/project"
)

// ManagedProfile holds every service Devtools manages. A plain `docker compose
// up` leaves inactive profiles alone, and Watch finds them with --profile.
const ManagedProfile = "managed"

// Runner executes the Compose CLI and returns its standard output.
type Runner func(ctx context.Context, args ...string) ([]byte, error)

// ConfigArgs is the one Compose invocation the adapter reads.
func ConfigArgs(projectDirectory, projectName string) []string {
	args := []string{"compose", "--project-directory", projectDirectory}
	if projectName != "" {
		args = append(args, "--project-name", projectName)
	}
	return append(args, "--profile", ManagedProfile, "config", "--format", "json")
}

// Load reads the resolved model of the project.
func Load(ctx context.Context, run Runner, projectDirectory, projectName string) (*Model, error) {
	out, err := run(ctx, ConfigArgs(projectDirectory, projectName)...)
	if err != nil {
		return nil, err
	}
	return Parse(out, projectDirectory)
}

// Model is the resolved Compose model. The resolved form already contains
// `.env` interpolation and `env_file` contents, so its hash is the revision.
type Model struct {
	Name      string
	Hash      string
	Directory string
	services  map[string]map[string]json.RawMessage
	volumes   map[string]topVolume
	networks  map[string]topNetwork
	secrets   map[string]topSecret
}

type topVolume struct {
	Name       string            `json:"name"`
	External   bool              `json:"external"`
	Driver     string            `json:"driver"`
	DriverOpts map[string]string `json:"driver_opts"`
}

type topNetwork struct {
	Name     string `json:"name"`
	External bool   `json:"external"`
}

type topSecret struct {
	Name        string `json:"name"`
	File        string `json:"file"`
	Environment string `json:"environment"`
	External    bool   `json:"external"`
	Content     string `json:"content"`
}

// Parse decodes `docker compose config --format json` output.
func Parse(data []byte, projectDirectory string) (*Model, error) {
	var raw struct {
		Name     string                                `json:"name"`
		Services map[string]map[string]json.RawMessage `json:"services"`
		Volumes  map[string]topVolume                  `json:"volumes"`
		Networks map[string]topNetwork                 `json:"networks"`
		Secrets  map[string]topSecret                  `json:"secrets"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("Compose config output is not the expected JSON: %w", err)
	}
	if raw.Name == "" {
		return nil, fmt.Errorf("Compose config output has no project name")
	}
	sum := sha256.Sum256(data)
	return &Model{Name: raw.Name, Hash: "sha256:" + hex.EncodeToString(sum[:]), Directory: realPath(projectDirectory), services: raw.Services, volumes: raw.Volumes, networks: raw.Networks, secrets: raw.Secrets}, nil
}

func absolute(path string) string {
	if resolved, err := filepath.Abs(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// realPath resolves symbolic links and relative forms. A path that does not
// exist stays lexical.
func realPath(path string) string { return resolveWithin(path, 40) }

// resolveWithin resolves at most depth links. A missing leaf still resolves
// through the links of its existing ancestors, and a dangling link through
// its target, so a link out of the project cannot hide behind a path that
// does not exist yet. A link loop resolves to "", which no directory contains.
func resolveWithin(path string, depth int) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	if depth == 0 {
		return ""
	}
	path = filepath.Clean(path)
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	parent = resolveWithin(parent, depth-1)
	if parent == "" {
		return ""
	}
	path = filepath.Join(parent, filepath.Base(path))
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return ""
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(parent, target)
		}
		return resolveWithin(target, depth-1)
	}
	return path
}

// supportedFields lists every service field a managed service may use.
// Anything else cannot be mapped to the controller's container input.
var supportedFields = map[string]bool{
	"profiles": true, "image": true, "build": true, "pull_policy": true,
	"command": true, "entrypoint": true, "working_dir": true, "user": true,
	"environment": true, "healthcheck": true, "depends_on": true,
	"networks": true, "volumes": true, "secrets": true, "develop": true,
	// Applied by the engine; see runtimeFields.
	"restart": true, "mem_limit": true, "memswap_limit": true, "mem_reservation": true,
	"cpus": true, "pids_limit": true, "shm_size": true, "ulimits": true, "deploy": true,
	"read_only": true, "tmpfs": true, "cap_add": true, "cap_drop": true, "security_opt": true,
	"extra_hosts": true, "init": true, "stop_signal": true, "stop_grace_period": true,
	"logging": true, "expose": true,
}

var hints = map[string]string{
	"ports":        "publish through proxies.NAME.compose instead",
	"network_mode": "managed services join the project network",
	"volumes_from": "declare the named volumes directly",
}

type service struct {
	Profiles []string        `json:"profiles"`
	Image    string          `json:"image"`
	Build    json.RawMessage `json:"build"`
	// PullPolicy only concerns how the host Compose prepares the image.
	PullPolicy string                       `json:"pull_policy"`
	Command    []string                     `json:"command"`
	Entrypoint []string                     `json:"entrypoint"`
	WorkingDir string                       `json:"working_dir"`
	User       string                       `json:"user"`
	Env        map[string]*string           `json:"environment"`
	Health     *healthcheck                 `json:"healthcheck"`
	DependsOn  map[string]dependency        `json:"depends_on"`
	Networks   map[string]*serviceNetwork   `json:"networks"`
	Volumes    []serviceVolume              `json:"volumes"`
	Secrets    []serviceSecret              `json:"secrets"`
	Develop    *struct{ Watch []watchRule } `json:"develop"`
	runtimeFields
}

type healthcheck struct {
	Test          []string `json:"test"`
	Interval      string   `json:"interval"`
	Timeout       string   `json:"timeout"`
	StartPeriod   string   `json:"start_period"`
	StartInterval string   `json:"start_interval"`
	Retries       *int     `json:"retries"`
	Disable       bool     `json:"disable"`
}

type dependency struct {
	Condition string `json:"condition"`
	Required  *bool  `json:"required"`
	Restart   bool   `json:"restart"`
}

type serviceNetwork struct {
	Aliases []string `json:"aliases"`
}

type serviceVolume struct {
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
	Volume   *struct {
		NoCopy  bool   `json:"nocopy"`
		Subpath string `json:"subpath"`
	} `json:"volume"`
	Tmpfs *struct {
		Size json.RawMessage `json:"size"`
		Mode json.RawMessage `json:"mode"`
	} `json:"tmpfs"`
	Bind *struct {
		// Compose prints create_host_path only when it is off.
		CreateHostPath *bool  `json:"create_host_path"`
		Propagation    string `json:"propagation"`
		SELinux        string `json:"selinux"`
		Recursive      string `json:"recursive"`
	} `json:"bind"`
	// Consistency has no effect on any current engine.
	Consistency string `json:"consistency"`
	// Options of a mount type Devtools rejects by type, with a clearer reason.
	Image json.RawMessage `json:"image"`
}

type serviceSecret struct {
	Source string          `json:"source"`
	Target string          `json:"target"`
	UID    string          `json:"uid"`
	GID    string          `json:"gid"`
	Mode   json.RawMessage `json:"mode"`
}

type watchRule struct {
	Path   string   `json:"path"`
	Action string   `json:"action"`
	Target string   `json:"target"`
	Ignore []string `json:"ignore"`
	Exec   *struct {
		Command []string `json:"command"`
	} `json:"exec"`
}

// Targets maps each Compose service that devtools.toml manages to the
// command that starts it as a dependency: of several commands on one
// service, the one named like the service, then one that keeps the Compose
// command, then the first by name.
func Targets(p project.Context) map[string]string {
	out := map[string]string{}
	names := make([]string, 0, len(p.Commands))
	for name := range p.Commands {
		names = append(names, name)
	}
	sort.Strings(names)
	rank := func(name string) int {
		switch c := p.Commands[name]; {
		case name == c.Compose.Service:
			return 0
		case len(c.Exec) == 0:
			return 1
		}
		return 2
	}
	for _, name := range names {
		if c := p.Commands[name]; c.Compose != nil {
			if current, taken := out[c.Compose.Service]; !taken || rank(name) < rank(current) {
				out[c.Compose.Service] = name
			}
		}
	}
	return out
}

// Select is Targets for a request: a service that several commands use,
// such as a tools service with a migration and a test job, belongs to the
// one the request names. One request cannot name two commands of a service,
// which runs as one container.
func Select(p project.Context, commands []string) (map[string]string, error) {
	out := Targets(p)
	chosen := map[string]string{}
	for _, name := range commands {
		c, ok := p.Commands[name]
		if !ok || c.Compose == nil {
			continue
		}
		service := c.Compose.Service
		if other, taken := chosen[service]; taken && other != name {
			return nil, fmt.Errorf("%s and %s both use Compose service %s; request them one at a time", other, name, service)
		}
		chosen[service], out[service] = name, name
	}
	return out, nil
}

// Check validates every managed service and the whole dependency graph
// before any request uses the model. It reports all problems at once.
func (m *Model) Check(p project.Context) []dockerspec.Rejection {
	targets := Targets(p)
	reserved := m.Reserved()
	var out []dockerspec.Rejection
	var specs []dockerspec.Spec
	for _, name := range sortedKeys(targets) {
		spec, rejections := m.decode(name, targets, p)
		if len(rejections) == 0 {
			// The kind comes from the invocation; either kind validates alike.
			spec.Kind = dockerspec.KindService
			rejections = spec.Validate(reserved)
		}
		specs = append(specs, spec)
		out = append(out, rejections...)
	}
	out = append(out, checkBinds(specs)...)
	out = append(out, m.checkGraph(targets)...)
	return append(out, m.checkNetworks(p, targets)...)
}

// checkBinds rejects a mount of a path inside a folder that some service
// mounts writable. That service could replace the path with a link, and the
// engine follows links again at every start: the mount would then reach
// anywhere on the host.
func checkBinds(specs []dockerspec.Spec) []dockerspec.Rejection {
	var out []dockerspec.Rejection
	for _, spec := range specs {
		for i, v := range spec.Volumes {
			if v.Type != "bind" {
				continue
			}
			for _, other := range specs {
				at := slices.IndexFunc(other.Volumes, func(o dockerspec.Volume) bool {
					return o.Type == "bind" && !o.ReadOnly && dockerspec.Below(v.Path, o.Path)
				})
				if at < 0 {
					continue
				}
				out = append(out, dockerspec.Rejection{Service: spec.Service, Field: fmt.Sprintf("volumes[%d]", i), Reason: fmt.Sprintf("mounts %s inside %s, which %s mounts writable and could replace with a link out of the project; make that mount read_only or keep the two folders apart", v.Folder(), other.Volumes[at].Folder(), other.Service)})
				break
			}
		}
	}
	return out
}

// Reserved lists volumes mounted by services outside profile `managed`, such
// as the Devtools state and control volumes. Managed services may share a
// volume with each other, whether or not devtools.toml selects them yet.
func (m *Model) Reserved() map[string]bool {
	reserved := map[string]bool{}
	for _, fields := range m.services {
		var profiles []string
		if raw, ok := fields["profiles"]; ok && json.Unmarshal(raw, &profiles) == nil && contains(profiles, ManagedProfile) {
			continue
		}
		var volumes []serviceVolume
		if raw, ok := fields["volumes"]; ok && json.Unmarshal(raw, &volumes) == nil {
			for _, v := range volumes {
				if v.Type == "volume" && v.Source != "" {
					reserved[v.Source] = true
				}
			}
		}
	}
	return reserved
}

// Spec translates one managed service. Check must have passed.
func (m *Model) Spec(p project.Context, commandName string, kind dockerspec.Kind) (dockerspec.Spec, []dockerspec.Rejection) {
	command, ok := p.Commands[commandName]
	if !ok || command.Compose == nil {
		return dockerspec.Spec{}, []dockerspec.Rejection{{Service: commandName, Reason: "is not a Compose target in devtools.toml"}}
	}
	targets := Targets(p)
	spec, rejections := m.decode(command.Compose.Service, targets, p)
	if len(rejections) > 0 {
		return dockerspec.Spec{}, rejections
	}
	spec.Command = commandName
	spec.Kind = kind
	if len(command.Exec) > 0 {
		// devtools.toml exec replaces the container command, like Compose command.
		// Its values arrive with the launcher, so only the environment has them.
		expanded, e := project.ExpandExec(command.Exec, nil)
		if e != nil {
			return dockerspec.Spec{}, []dockerspec.Rejection{{Service: spec.Service, Field: "exec", Reason: fmt.Sprintf("of commands.%s cannot use ${...}; bindings arrive as environment variables, and $${NAME} passes ${NAME} on to a shell in the container", commandName)}}
		}
		spec.Cmd = expanded
	}
	// The host's order: the command's bundle, then the project's.
	bundle := command.Bundle
	if bundle == "" {
		bundle = p.Bundle
	}
	spec.Values = dockerspec.Values{Env: command.Env, Bundle: bundle, Inject: command.Inject, ValuesUpdate: command.ValuesUpdate}
	for name, b := range command.Bind {
		if spec.Values.Bind == nil {
			spec.Values.Bind = map[string]dockerspec.Binding{}
		}
		spec.Values.Bind[name] = dockerspec.Binding{Proxy: b.Proxy, Format: b.Format, Profile: b.Profile, Instance: b.Instance, Template: b.Template}
	}
	if rejections := spec.Validate(m.Reserved()); len(rejections) > 0 {
		return dockerspec.Spec{}, rejections
	}
	return spec, nil
}

func (m *Model) decode(name string, targets map[string]string, p project.Context) (dockerspec.Spec, []dockerspec.Rejection) {
	var out []dockerspec.Rejection
	reject := func(field, format string, args ...any) {
		out = append(out, dockerspec.Rejection{Service: name, Field: field, Reason: fmt.Sprintf(format, args...)})
	}
	fields, ok := m.services[name]
	if !ok {
		// The model holds only active services: a service in another profile
		// is absent exactly like a missing one.
		reject("", "is selected by commands.%s.compose but is not a service in Compose profile %q; add profiles: [%s] to it", targets[name], ManagedProfile, ManagedProfile)
		return dockerspec.Spec{}, out
	}
	for _, field := range sortedKeys(fields) {
		if supportedFields[field] || isNull(fields[field]) {
			continue
		}
		if hint := hints[field]; hint != "" {
			reject(field, "is not supported for managed services; %s", hint)
		} else {
			reject(field, "is not supported for managed services")
		}
	}
	if len(out) > 0 {
		return dockerspec.Spec{}, out
	}
	encoded, _ := json.Marshal(fields)
	var svc service
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	// Nested options (ipv4_address, bind propagation, ...) cannot be mapped
	// either; dropping them silently would run a different container.
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&svc); err != nil {
		reject("", "uses an option Devtools cannot map: %s", strings.TrimPrefix(err.Error(), "json: "))
		return dockerspec.Spec{}, out
	}
	if !contains(svc.Profiles, ManagedProfile) {
		reject("profiles", "must include %q so that only Devtools starts it", ManagedProfile)
	}
	sum := sha256.Sum256(encoded)
	spec := dockerspec.Spec{
		Project:    m.Name,
		Service:    name,
		Image:      dockerspec.Image{Ref: svc.Image, Build: len(svc.Build) > 0 && !isNull(svc.Build)},
		Entrypoint: unescapeAll(svc.Entrypoint),
		Cmd:        unescapeAll(svc.Command),
		WorkingDir: unescape(svc.WorkingDir),
		User:       unescape(svc.User),
		Labels:     dockerspec.ComposeLabels(m.Name, name, hex.EncodeToString(sum[:])),
		Provenance: dockerspec.Provenance{ProjectDirectory: m.Directory, ModelHash: m.Hash},
	}
	if spec.Image.Ref == "" && spec.Image.Build {
		// Compose names a built image <project>-<service> unless image is set.
		spec.Image.Ref = m.Name + "-" + name
	}
	spec.Runtime = svc.runtime(reject)
	for _, key := range sortedKeys(svc.Env) {
		value := svc.Env[key]
		if value == nil {
			// Compose takes a variable without a value out of the image's.
			spec.UnsetEnv = append(spec.UnsetEnv, key)
			continue
		}
		if spec.Env == nil {
			spec.Env = map[string]string{}
		}
		spec.Env[key] = unescape(*value)
	}
	if h := svc.Health; h != nil {
		switch {
		case h.Disable || len(h.Test) > 0 && h.Test[0] == "NONE":
			spec.Ready = &dockerspec.Healthcheck{Test: []string{"NONE"}}
		case len(h.Test) == 0:
			reject("healthcheck", "has no test; repeat the image's own test here so Devtools can wait for it")
		default:
			spec.Ready = &dockerspec.Healthcheck{Test: unescapeAll(h.Test), Interval: h.Interval, Timeout: h.Timeout, StartPeriod: h.StartPeriod, StartInterval: h.StartInterval}
			if h.Retries != nil {
				spec.Ready.Retries = *h.Retries
			}
		}
	}
	for _, dep := range sortedKeys(svc.DependsOn) {
		if d := svc.DependsOn[dep]; d.Restart {
			reject("depends_on."+dep, "restart: true is not supported; replace both with `project up`")
		} else if d.Required != nil && !*d.Required {
			reject("depends_on."+dep, "required: false is not supported; remove the dependency or require it")
		}
		condition := svc.DependsOn[dep].Condition
		if condition == "" {
			condition = "service_started" // the Compose default
		}
		spec.DependsOn = append(spec.DependsOn, dockerspec.Dependency{Service: dep, Condition: condition})
	}
	for _, key := range sortedKeys(svc.Networks) {
		top, declared := m.networks[key]
		switch {
		case !declared:
			reject("networks."+key, "is not declared in the Compose file")
		case top.External && contains([]string{"host", "none", "bridge", "default"}, top.Name):
			// These share the host's network, or have no names to resolve.
			reject("networks."+key, "is the engine's own network %q; use one made with `docker network create`", top.Name)
		default:
			network := dockerspec.Network{Name: top.Name, External: top.External}
			if n := svc.Networks[key]; n != nil {
				network.Aliases = unescapeAll(n.Aliases)
			}
			spec.Networks = append(spec.Networks, network)
		}
	}
	for i, v := range svc.Volumes {
		field := fmt.Sprintf("volumes[%d]", i)
		switch v.Type {
		case "volume":
			if v.Volume != nil && (v.Volume.NoCopy || v.Volume.Subpath != "") {
				reject(field, "volume options are not supported")
			}
			if v.Source != "" {
				top, declared := m.volumes[v.Source]
				switch {
				case !declared:
					reject(field, "volume %q is not declared in the Compose file", v.Source)
				case top.External:
					reject(field, "volume %q is external; managed services use Devtools volumes", v.Source)
				case top.Driver != "" && top.Driver != "local" || len(top.DriverOpts) > 0:
					reject(field, "volume %q sets a driver or driver_opts, which can mount host paths", v.Source)
				}
			}
			spec.Volumes = append(spec.Volumes, dockerspec.Volume{Type: "volume", Name: v.Source, Target: unescape(v.Target), ReadOnly: v.ReadOnly})
		case "tmpfs":
			if v.Tmpfs != nil {
				reject(field, "tmpfs options are not supported")
			}
			spec.Volumes = append(spec.Volumes, dockerspec.Volume{Type: "tmpfs", Target: unescape(v.Target), ReadOnly: v.ReadOnly})
		case "bind":
			create := true
			if b := v.Bind; b != nil {
				if b.Propagation != "" && b.Propagation != "rprivate" || b.SELinux != "" || b.Recursive != "" {
					reject(field, "bind options other than create_host_path are not supported; remove propagation, selinux (z, Z) and recursive")
					continue
				}
				create = b.CreateHostPath == nil || *b.CreateHostPath
			}
			// The path a link leads to is mounted, so the link cannot be
			// pointed elsewhere later. Host paths outside the checkout are
			// not visible here, and Compose resolved `~` for this container.
			source := unescape(v.Source)
			relative, inside := m.inside(source)
			if inside {
				relative, inside = within(m.Directory, realPath(source))
			}
			if !inside {
				reject(field, "mounts %s, which is not inside the project directory; use a path like ./data, a named volume or tmpfs", source)
				continue
			}
			spec.Volumes = append(spec.Volumes, dockerspec.Volume{Type: "bind", Path: filepath.ToSlash(relative), Create: create, Target: unescape(v.Target), ReadOnly: v.ReadOnly})
		default:
			reject(field, "type %q is not supported; use a named volume, a project folder or tmpfs", v.Type)
		}
	}
	secretEnv := map[string]string{}
	if p.Compose != nil {
		secretEnv = p.Compose.SecretEnv
	}
	for i, s := range svc.Secrets {
		field := fmt.Sprintf("secrets[%d]", i)
		top, declared := m.secrets[s.Source]
		mode, modeErr := secretMode(s.Mode)
		switch {
		case !declared:
			reject(field, "secret %q is not declared in the Compose file", s.Source)
		case top.Environment == "":
			reject(field, "secret %q must use environment:; Devtools delivers it from the vault", s.Source)
		case secretEnv[top.Environment] == "":
			reject(field, "secret %q reads %s, which [compose] secret_env does not map to a vault secret", s.Source, top.Environment)
		case modeErr != nil:
			reject(field, "mode %s is not an octal file permission", string(s.Mode))
		default:
			target := unescape(s.Target)
			if target == "" {
				target = "/run/secrets/" + s.Source
			} else if !strings.HasPrefix(target, "/") {
				target = "/run/secrets/" + target
			}
			spec.Secrets = append(spec.Secrets, dockerspec.Secret{Name: s.Source, Vault: secretEnv[top.Environment], Target: target, UID: unescape(s.UID), GID: unescape(s.GID), Mode: mode})
		}
	}
	if svc.Develop != nil {
		ignored, err := m.buildIgnore(svc.Build)
		if err != nil {
			reject("build", "has a .dockerignore Devtools cannot read: %s", err.Error())
		}
		for i, rule := range svc.Develop.Watch {
			field := fmt.Sprintf("develop.watch[%d]", i)
			if rule.Action == "rebuild" {
				reject(field, "action rebuild recreates the container outside Devtools; use sync, sync+restart, or sync+exec and run `docker compose build` before `project up`")
				continue
			}
			// Compose prints the path without resolving links inside the project,
			// so a link pointing elsewhere is checked by where it resolves.
			relative, inside := m.inside(unescape(rule.Path))
			if !inside {
				reject(field, "path %s is outside the project directory", rule.Path)
				continue
			}
			if svc.ReadOnly && isFile(unescape(rule.Path)) {
				// A directory gets a volume of its own; a file would be
				// written into the root filesystem.
				reject(field, "watches a single file, which cannot be written into a read_only container; watch its directory")
				continue
			}
			sync := dockerspec.Sync{Path: filepath.ToSlash(relative), Target: unescape(rule.Target), Action: rule.Action, Ignore: unescapeAll(rule.Ignore), Build: ignored}
			if rule.Exec != nil {
				sync.Exec = unescapeAll(rule.Exec.Command)
			}
			spec.Sync = append(spec.Sync, sync)
		}
	}
	return spec, out
}

// inside returns path relative to the project when neither the path nor what
// it links to leaves it. Compose keeps the directory as given in most paths
// and resolves only the first link of a watch path, so the project can appear
// under any spelling; it is the ancestor that resolves to the directory.
func (m *Model) inside(path string) (string, bool) {
	path = absolute(path)
	relative, inside := within(m.Directory, path)
	for ancestor := path; !inside; ancestor = filepath.Dir(ancestor) {
		if at, same := within(m.Directory, realPath(ancestor)); same && at == "." {
			relative, inside = within(ancestor, path)
		} else if ancestor == filepath.Dir(ancestor) {
			return "", false
		}
	}
	if resolved := realPath(path); resolved != path {
		_, inside = within(m.Directory, resolved)
	}
	return relative, inside
}

// buildIgnore reads the .dockerignore Compose Watch applies to the watched
// paths of a built service: the Dockerfile's own, or the build context's. A
// context outside the project has none Devtools can see, and no watched path
// is below it.
func (m *Model) buildIgnore(raw json.RawMessage) (*dockerspec.BuildIgnore, error) {
	if len(raw) == 0 || isNull(raw) {
		return nil, nil
	}
	var build struct {
		Context    string `json:"context"`
		Dockerfile string `json:"dockerfile"`
	}
	if err := json.Unmarshal(raw, &build); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(build.Context) {
		return nil, nil // a remote context
	}
	relative, inside := m.inside(unescape(build.Context))
	if !inside {
		return nil, nil
	}
	names := []string{".dockerignore"}
	if build.Dockerfile != "" {
		names = []string{unescape(build.Dockerfile) + ".dockerignore", ".dockerignore"}
	}
	for _, name := range names {
		file := name
		if !filepath.IsAbs(file) {
			file = filepath.Join(relative, name)
		} else if file, inside = m.inside(file); !inside {
			continue
		}
		if _, inside := m.inside(filepath.Join(m.Directory, file)); !inside {
			continue
		}
		data, err := os.ReadFile(filepath.Join(m.Directory, file))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var patterns []string
		for _, line := range strings.Split(strings.TrimPrefix(string(data), "\ufeff"), "\n") {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
				patterns = append(patterns, line)
			}
		}
		if len(patterns) == 0 {
			return nil, nil
		}
		return &dockerspec.BuildIgnore{Path: filepath.ToSlash(relative), Ignore: patterns}, nil
	}
	return nil, nil
}

// checkNetworks rejects a network that only managed services use: Compose
// creates a network when it starts a service on it, and it starts none of
// these. An external network is made by someone else.
func (m *Model) checkNetworks(p project.Context, targets map[string]string) []dockerspec.Rejection {
	created := map[string]bool{}
	members := func(fields map[string]json.RawMessage) []string {
		var networks map[string]json.RawMessage
		_ = json.Unmarshal(fields["networks"], &networks)
		return sortedKeys(networks)
	}
	for _, fields := range m.services {
		var profiles []string
		if raw, ok := fields["profiles"]; ok && json.Unmarshal(raw, &profiles) == nil && contains(profiles, ManagedProfile) {
			continue
		}
		for _, name := range members(fields) {
			created[name] = true
		}
	}
	var out []dockerspec.Rejection
	for _, service := range sortedKeys(targets) {
		for _, name := range members(m.services[service]) {
			if !created[name] && !m.networks[name].External {
				out = append(out, dockerspec.Rejection{Service: service, Field: "networks." + name, Reason: "is used only by managed services, so Compose never creates it; add it to the networks of the devtools service"})
			}
		}
	}
	// A service on external networks alone may be out of the gateway's reach.
	settings := project.Ingress{}
	if p.Ingress != nil {
		settings = *p.Ingress
	}
	gateway := settings.WithDefaults().Service
	reach := members(m.services[gateway])
	for _, name := range sortedKeys(p.DockerProxies) {
		service := p.DockerProxies[name].Compose.Service
		joined := members(m.services[service])
		if targets[service] == "" || len(joined) == 0 || slices.ContainsFunc(joined, func(n string) bool { return contains(reach, n) }) {
			continue
		}
		out = append(out, dockerspec.Rejection{Service: service, Field: "networks", Reason: fmt.Sprintf("share none with %s, so proxies.%s cannot reach it; add a network of %s to it", gateway, name, gateway)})
	}
	return out
}

// checkGraph requires every dependency of a managed service to be managed
// too, so Devtools can start it, and rejects cycles.
func (m *Model) checkGraph(targets map[string]string) []dockerspec.Rejection {
	var out []dockerspec.Rejection
	edges := map[string][]string{}
	for _, name := range sortedKeys(targets) {
		fields, ok := m.services[name]
		if !ok {
			continue
		}
		var deps map[string]dependency
		if raw, ok := fields["depends_on"]; ok && !isNull(raw) {
			if err := json.Unmarshal(raw, &deps); err != nil {
				continue
			}
		}
		for _, dep := range sortedKeys(deps) {
			if _, managed := targets[dep]; !managed {
				out = append(out, dockerspec.Rejection{Service: name, Field: "depends_on." + dep, Reason: fmt.Sprintf("is not a Compose target in devtools.toml; add commands.%s.compose = { service = %q }", dep, dep)})
				continue
			}
			// Conditions are validated with the spec (dockerspec.Validate).
			edges[name] = append(edges[name], dep)
		}
	}
	state := map[string]int{}
	var visit func(string, []string) bool
	visit = func(name string, trail []string) bool {
		switch state[name] {
		case 1:
			out = append(out, dockerspec.Rejection{Service: name, Field: "depends_on", Reason: "forms a cycle: " + strings.Join(append(trail, name), " -> ")})
			return false
		case 2:
			return true
		}
		state[name] = 1
		for _, dep := range edges[name] {
			if !visit(dep, append(trail, name)) {
				return false
			}
		}
		state[name] = 2
		return true
	}
	for _, name := range sortedKeys(targets) {
		visit(name, nil)
	}
	return out
}

// within reports path relative to directory when it does not leave it.
func within(directory, path string) (string, bool) {
	relative, err := filepath.Rel(directory, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", false
	}
	return relative, true
}

// Compose output keeps `$$` escaped; the engine receives a literal `$`.
func unescape(value string) string { return strings.ReplaceAll(value, "$$", "$") }

func unescapeAll(values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = unescape(value)
	}
	return out
}

// secretMode reads Compose's octal string ("0400") or a plain number.
func secretMode(raw json.RawMessage) (uint32, error) {
	if len(raw) == 0 || isNull(raw) {
		return 0o444, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		value, err := strconv.ParseUint(text, 8, 32)
		if err != nil || value > 0o777 {
			return 0, fmt.Errorf("invalid mode")
		}
		return uint32(value), nil
	}
	var number uint32
	if err := json.Unmarshal(raw, &number); err != nil || number > 0o777 {
		return 0, fmt.Errorf("invalid mode")
	}
	return number, nil
}

func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
