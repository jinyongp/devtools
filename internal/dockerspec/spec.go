// Package dockerspec defines the Devtools execution spec of a Docker mode
// service or job. The spec carries everything the controller needs to create
// one container, so lifecycle and recovery never read the Compose model again.
// Validation, field rejection and ownership rules live here, on the controller
// side; the Compose adapter only translates.
package dockerspec

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jinyongp/devtools/internal/lazyregexp"
)

// Kind is chosen by the invocation, not by configuration: `project up NAME`
// keeps a service running, `run NAME` runs a job until it exits.
type Kind string

const (
	KindService Kind = "service"
	KindJob     Kind = "job"
)

// Spec is the complete, Compose-independent input for one managed container.
type Spec struct {
	// Engine and Project scope every resource the spec creates.
	Engine  string `json:"engine"`
	Project string `json:"project"`
	Service string `json:"service"`
	// Command is the devtools.toml command that selected this service.
	Command string `json:"command"`
	Kind    Kind   `json:"kind"`
	Image   Image  `json:"image"`
	// Entrypoint is nil to keep the image's own and empty to clear it.
	Entrypoint []string          `json:"entrypoint,omitzero"`
	Cmd        []string          `json:"cmd,omitempty"`
	WorkingDir string            `json:"working_dir,omitempty"`
	User       string            `json:"user,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	// UnsetEnv names image variables the container does not get.
	UnsetEnv  []string     `json:"unset_env,omitempty"`
	Values    Values       `json:"values"`
	Networks  []Network    `json:"networks,omitempty"`
	Volumes   []Volume     `json:"volumes,omitempty"`
	Secrets   []Secret     `json:"secrets,omitempty"`
	Ready     *Healthcheck `json:"ready,omitempty"`
	Sync      []Sync       `json:"sync,omitempty"`
	DependsOn []Dependency `json:"depends_on,omitempty"`
	Runtime   Runtime      `json:"runtime,omitzero"`
	// Labels are the Compose labels that let Compose Watch find the container.
	Labels     map[string]string `json:"labels"`
	Provenance Provenance        `json:"provenance"`
}

// Image is resolved to an exact ID and platform when a request is prepared.
type Image struct {
	Ref      string `json:"ref"`
	Build    bool   `json:"build,omitempty"`
	ID       string `json:"id,omitempty"`
	Platform string `json:"platform,omitempty"`
}

// Values is the devtools.toml value selection for the container.
type Values struct {
	Env          string             `json:"env,omitempty"`
	Bundle       string             `json:"bundle,omitempty"`
	Inject       bool               `json:"inject,omitempty"`
	ValuesUpdate string             `json:"values_update,omitempty"`
	Bind         map[string]Binding `json:"bind,omitempty"`
}

// Binding is a devtools.toml bind entry: a Compose proxy URL or a template.
type Binding struct {
	Proxy    string  `json:"proxy,omitempty"`
	Format   string  `json:"format,omitempty"`
	Profile  string  `json:"profile,omitempty"`
	Instance string  `json:"instance,omitempty"`
	Template *string `json:"template,omitempty"`
}

type Network struct {
	Name    string   `json:"name"`
	Aliases []string `json:"aliases,omitempty"`
	// External is a network made outside this Compose project, which other
	// projects may share.
	External bool `json:"external,omitempty"`
}

// Volume is a named Devtools volume, a tmpfs or a bind of a project path.
// Name is the logical Compose volume key; the engine volume name comes from
// VolumeName at creation.
type Volume struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
	// Path is what a bind mounts, relative to the project directory; the
	// control service finds that directory on the host at creation.
	Path string `json:"path,omitempty"`
	// Create makes a missing bind source a directory, as Compose does.
	Create   bool   `json:"create,omitempty"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Secret is written by the launcher into the container's tmpfs.
type Secret struct {
	Name   string `json:"name"`
	Vault  string `json:"vault"`
	Target string `json:"target"`
	UID    string `json:"uid,omitempty"`
	GID    string `json:"gid,omitempty"`
	Mode   uint32 `json:"mode"`
}

type Healthcheck struct {
	Test          []string `json:"test"`
	Interval      string   `json:"interval,omitempty"`
	Timeout       string   `json:"timeout,omitempty"`
	StartPeriod   string   `json:"start_period,omitempty"`
	StartInterval string   `json:"start_interval,omitempty"`
	Retries       int      `json:"retries,omitempty"`
}

// Disabled reports a service that turns off its image's healthcheck.
func (h *Healthcheck) Disabled() bool {
	return h != nil && len(h.Test) > 0 && h.Test[0] == "NONE"
}

// Healthy reports a service whose readiness its healthcheck decides.
func (s Spec) Healthy() bool { return s.Ready != nil && !s.Ready.Disabled() }

// Sync copies a source path from the read-only checkout into a fresh volume
// on every start; Compose Watch keeps it current while it runs.
type Sync struct {
	Path   string   `json:"path"`
	Target string   `json:"target"`
	Action string   `json:"action"`
	Ignore []string `json:"ignore,omitempty"`
	Exec   []string `json:"exec,omitempty"`
	// Build is the build context whose .dockerignore also applies.
	Build *BuildIgnore `json:"build,omitempty"`
}

// BuildIgnore is the .dockerignore of a build context: its patterns are
// relative to Path, a directory of the checkout.
type BuildIgnore struct {
	Path   string   `json:"path"`
	Ignore []string `json:"ignore"`
}

type Dependency struct {
	Service   string `json:"service"`
	Condition string `json:"condition"`
}

// Provenance records which inputs produced the spec.
type Provenance struct {
	ProjectDirectory string `json:"project_directory"`
	ModelHash        string `json:"model_hash"`
	ConfigRevision   string `json:"config_revision,omitempty"`
}

// Watch actions that keep the container Devtools created. `rebuild`
// recreates the container through Compose and leaves an unrecorded resource.
var WatchActions = []string{"sync", "sync+restart", "sync+exec"}

// DependencyConditions are the Compose depends_on conditions the controller
// can observe on the containers it created.
var DependencyConditions = []string{"service_started", "service_healthy", "service_completed_successfully"}

// Compose labels that Compose Watch filters on.
const (
	LabelProject         = "com.docker.compose.project"
	LabelService         = "com.docker.compose.service"
	LabelOneoff          = "com.docker.compose.oneoff"
	LabelContainerNumber = "com.docker.compose.container-number"
	LabelConfigHash      = "com.docker.compose.config-hash"
)

// Ownership labels mark resources Devtools created. Anyone can set labels, so
// they identify candidates; ownership is decided against stored records.
const (
	OwnerPrefix  = "io.github.jinyongp.devtools."
	OwnerEngine  = OwnerPrefix + "engine"
	OwnerProject = OwnerPrefix + "project"
	OwnerService = OwnerPrefix + "service"
	OwnerVolume  = OwnerPrefix + "volume"
	OwnerRequest = OwnerPrefix + "request"
	// OwnerProfile is the key of the Devtools profile that recorded the
	// resource; a create answered for another profile is not taken as lost.
	OwnerProfile = OwnerPrefix + "profile"
)

// ComposeLabels are the five labels a managed container carries.
func ComposeLabels(project, service, configHash string) map[string]string {
	return map[string]string{
		LabelProject:         project,
		LabelService:         service,
		LabelOneoff:          "False",
		LabelContainerNumber: "1",
		LabelConfigHash:      configHash,
	}
}

var requestPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// VolumeName never takes Compose's `<project>_<volume>` form, so Compose
// neither adopts nor removes it, and includes the creating request because
// `docker volume create` silently returns an existing volume of the same name.
func VolumeName(project, volume, request string) (string, error) {
	if !requestPattern.MatchString(request) {
		return "", fmt.Errorf("volume request ID must be a lowercase UUID")
	}
	return "dvt-" + project + "-" + volume + "-" + strings.ReplaceAll(request, "-", ""), nil
}

// VolumeLabels carry ownership and deliberately omit the Compose project
// label, so `docker compose down -v` leaves Devtools volumes alone.
func VolumeLabels(engine, project, volume, request string) map[string]string {
	return map[string]string{OwnerEngine: engine, OwnerProject: project, OwnerVolume: volume, OwnerRequest: request}
}

// Rejection explains, in one line, why a spec cannot be applied.
type Rejection struct {
	Service string `json:"service"`
	Field   string `json:"field"`
	Reason  string `json:"reason"`
}

func (r Rejection) Error() string {
	if r.Field == "" {
		return fmt.Sprintf("Compose service %q: %s", r.Service, r.Reason)
	}
	return fmt.Sprintf("Compose service %q: %s %s", r.Service, r.Field, r.Reason)
}

var (
	namePattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	servicePattern = lazyregexp.New(`^[A-Za-z0-9._-]{1,128}$`)
	volumePattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
)

// SecretDir is the directory secret files are written into, and LauncherDir
// where the launcher volume is mounted read-only.
const (
	SecretDir   = "/run/secrets"
	LauncherDir = "/devtools-launcher"
)

// NeedsInput reports a service that receives profile values: injected
// values, bindings or Compose secrets. Such a service starts through the
// launcher with an input the devtools service prepared.
func (s Spec) NeedsInput() bool {
	return s.Values.Inject || len(s.Values.Bind) > 0 || len(s.Secrets) > 0
}

// LauncherRejection explains why a service that receives values cannot
// start through the launcher. A request may ask for values the service does
// not declare, so it is checked again then.
func (s Spec) LauncherRejection() *Rejection {
	if limit := s.Runtime.PidsLimit; s.NeedsInput() && limit > 0 && limit < launcherPids {
		return &Rejection{Service: s.Service, Field: "pids_limit", Reason: fmt.Sprintf("%d is too low to receive profile values; allow at least %d", limit, launcherPids)}
	}
	return nil
}

// Validate checks the spec before any engine effect. Reserved names the
// volumes of the Devtools and control services, which a managed container
// must never mount.
func (s Spec) Validate(reserved map[string]bool) []Rejection {
	var out []Rejection
	reject := func(field, format string, args ...any) {
		out = append(out, Rejection{Service: s.Service, Field: field, Reason: fmt.Sprintf(format, args...)})
	}
	if !namePattern.MatchString(s.Project) {
		reject("project", "is not a Compose project name")
	}
	if !servicePattern.MatchString(s.Service) {
		reject("service", "is not a Compose service name")
	}
	if s.Kind != KindService && s.Kind != KindJob {
		reject("kind", "must be service or job")
	}
	if s.Image.Ref == "" {
		reject("image", "is missing; set image or build")
	}
	if s.WorkingDir != "" && !path.IsAbs(s.WorkingDir) {
		reject("working_dir", "must be an absolute container path")
	}
	targets := map[string]bool{}
	claim := func(field, target string) {
		if !path.IsAbs(target) {
			reject(field, "target must be an absolute container path")
			return
		}
		target = path.Clean(target)
		if targets[target] {
			reject(field, "mounts %s twice", target)
		}
		targets[target] = true
	}
	for i, v := range s.Volumes {
		field := fmt.Sprintf("volumes[%d]", i)
		switch v.Type {
		case "volume":
			if v.Name != "" && !volumePattern.MatchString(v.Name) {
				reject(field, "has an invalid volume name")
			}
			if reserved[v.Name] {
				reject(field, "reuses volume %q of services Devtools does not manage, such as its own state; declare a separate volume", v.Name)
			}
		case "tmpfs":
			if v.Name != "" {
				reject(field, "tmpfs cannot name a volume")
			}
		case "bind":
			switch {
			case !insideProject(v.Path):
				reject(field, "path must stay inside the project directory")
			case !portable(v.Path):
				reject(field, "path %q means something else on some hosts; use / between names and none of \\ : or a trailing dot or space", v.Path)
			case !v.ReadOnly && controls(v.Path):
				reject(field, "mounts %s writable, which would let the container change what devtools, Compose or Git run on the host; add read_only: true or mount a subdirectory", v.Folder())
			}
		default:
			reject(field, "type %q is not supported; use a named volume, a project folder or tmpfs", v.Type)
		}
		claim(field, v.Target)
	}
	for i, secret := range s.Secrets {
		field := fmt.Sprintf("secrets[%d]", i)
		if secret.Vault == "" {
			reject(field, "has no vault secret")
		}
		if secret.Mode > 0o777 {
			reject(field, "mode %o is not a file permission", secret.Mode)
		}
		// The launcher writes secret files into a tmpfs it mounts there, so
		// no image directory is hidden.
		if path.Dir(secret.Target) != SecretDir || path.Base(secret.Target) != path.Clean(path.Base(secret.Target)) || strings.HasPrefix(path.Base(secret.Target), ".") {
			reject(field, "target %s must be a file directly in %s", secret.Target, SecretDir)
		}
		for _, id := range []string{secret.UID, secret.GID} {
			if id != "" {
				if n, err := strconv.Atoi(id); err != nil || n < 0 {
					reject(field, "uid and gid must be numbers")
				}
			}
		}
		claim(field, secret.Target)
	}
	// The secret tmpfs and the launcher take these directories whole.
	taken := []string{LauncherDir}
	if len(s.Secrets) > 0 {
		taken = append(taken, SecretDir)
	}
	s.Runtime.validate(reject, claim)
	if r := s.LauncherRejection(); r != nil {
		out = append(out, *r)
	}
	mounts := s.mounts()
	for _, target := range sortedKeys(mounts) {
		for _, dir := range taken {
			if target == dir || strings.HasPrefix(target, dir+"/") {
				reject(mounts[target], "target %s is where Docker mode mounts %s", target, dir)
			}
		}
	}
	for i, sync := range s.Sync {
		field := fmt.Sprintf("develop.watch[%d]", i)
		if !contains(WatchActions, sync.Action) {
			reject(field, "action %q is not supported; use %s", sync.Action, strings.Join(WatchActions, ", "))
		}
		if !insideProject(sync.Path) {
			reject(field, "path must stay inside the project directory")
		}
		if !path.IsAbs(sync.Target) {
			reject(field, "target must be an absolute container path")
		}
		// Copied sources would land in the project folder itself, or in a
		// read-only one, unless the rule leaves out what is mounted there.
		for _, v := range s.Volumes {
			to, at := path.Clean(sync.Target), path.Clean(v.Target)
			if v.Type != "bind" {
				continue
			}
			if to == at || strings.HasPrefix(to, at+"/") {
				reject(field, "target %s is in the mount of %s at %s, which already shows changes; remove this rule or the mount", to, v.Folder(), at)
				continue
			}
			rel, nested := strings.CutPrefix(at, strings.TrimSuffix(to, "/")+"/")
			if !nested {
				continue
			}
			filter, err := sync.Filter()
			if err != nil {
				reject(field, "%v", err)
			} else if ignored, _ := filter.Ignored(rel); !ignored {
				reject(field, "copies into the mount of %s at %s, which already shows changes; add %s/ to ignore", v.Folder(), at, rel)
			}
		}
		if (sync.Action == "sync+exec") != (len(sync.Exec) > 0) {
			reject(field, "exec.command is required exactly for sync+exec")
		}
	}
	for i, network := range s.Networks {
		if network.Name == "" {
			reject(fmt.Sprintf("networks[%d]", i), "has no name")
		}
	}
	for i, dep := range s.DependsOn {
		field := fmt.Sprintf("depends_on[%d]", i)
		if !servicePattern.MatchString(dep.Service) || dep.Service == s.Service {
			reject(field, "must name another Compose service")
		}
		if !contains(DependencyConditions, dep.Condition) {
			reject(field, "condition %q is not supported; use %s", dep.Condition, strings.Join(DependencyConditions, ", "))
		}
	}
	want := ComposeLabels(s.Project, s.Service, s.Labels[LabelConfigHash])
	if s.Labels[LabelConfigHash] == "" || len(s.Labels) != len(want) {
		reject("labels", "must be exactly the five Compose labels")
	} else {
		for key, value := range want {
			if s.Labels[key] != value {
				reject("labels", "%s must be %q", key, value)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Field < out[j].Field })
	return out
}

func sortedKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
