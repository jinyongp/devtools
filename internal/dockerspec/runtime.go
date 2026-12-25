package dockerspec

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Runtime holds the Compose settings the engine applies by itself: restart
// policy, resource limits and hardening. None of them reaches outside the
// container beyond what the engine gives every container.
type Runtime struct {
	// Restart is always, unless-stopped or on-failure; empty never restarts.
	// A job runs once whatever its service says, as in `docker compose run`.
	Restart           string            `json:"restart,omitempty"`
	RestartRetries    int               `json:"restart_retries,omitempty"`
	Memory            int64             `json:"memory,omitempty"`
	MemorySwap        int64             `json:"memory_swap,omitempty"`
	MemoryReservation int64             `json:"memory_reservation,omitempty"`
	NanoCPUs          int64             `json:"nano_cpus,omitempty"`
	PidsLimit         int64             `json:"pids_limit,omitempty"`
	ShmSize           int64             `json:"shm_size,omitempty"`
	Ulimits           []Ulimit          `json:"ulimits,omitempty"`
	ReadOnly          bool              `json:"read_only,omitempty"`
	Tmpfs             map[string]string `json:"tmpfs,omitempty"`
	CapAdd            []string          `json:"cap_add,omitempty"`
	CapDrop           []string          `json:"cap_drop,omitempty"`
	SecurityOpt       []string          `json:"security_opt,omitempty"`
	// ExtraHosts are host:address pairs; the address may be host-gateway.
	ExtraHosts []string `json:"extra_hosts,omitempty"`
	Init       *bool    `json:"init,omitempty"`
	StopSignal string   `json:"stop_signal,omitempty"`
	// StopSeconds is the grace period before the engine kills; nil keeps the
	// controller's own.
	StopSeconds *int     `json:"stop_seconds,omitempty"`
	Logging     *Logging `json:"logging,omitempty"`
}

type Ulimit struct {
	Name string `json:"name"`
	Soft int64  `json:"soft"`
	Hard int64  `json:"hard"`
}

type Logging struct {
	Driver  string            `json:"driver,omitempty"`
	Options map[string]string `json:"options,omitempty"`
}

// defaultCapabilities are what the engine gives a container that asks for
// nothing. A managed service may give some up and take them back, but gets
// no capability beyond them.
var defaultCapabilities = []string{
	"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD",
	"NET_BIND_SERVICE", "NET_RAW", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT",
}

// LauncherCapabilities are what a container that starts as root for its
// launcher needs around a command of another user: to give secret files
// their owner, become that user and give up what it borrowed, and for its
// root processes, such as init, healthchecks and Compose Watch, to signal
// the command and reach that user's files.
var LauncherCapabilities = []string{"CHOWN", "DAC_OVERRIDE", "KILL", "SETGID", "SETUID", "SETPCAP"}

// launcherPids is what the launcher's threads take with room to spare.
const launcherPids = 16

func capability(name string) string {
	return strings.TrimPrefix(strings.ToUpper(name), "CAP_")
}

// Borrowed lists the launcher's capabilities the service itself does not
// have. The container gets them, and the launcher drops them before it
// starts the service's command.
func (r Runtime) Borrowed() []string {
	has := map[string]bool{}
	for _, name := range defaultCapabilities {
		has[name] = true
	}
	for _, name := range r.CapDrop {
		if capability(name) == "ALL" {
			clear(has)
			break
		}
		delete(has, capability(name))
	}
	for _, name := range r.CapAdd {
		has[capability(name)] = true
	}
	var out []string
	for _, name := range LauncherCapabilities {
		if !has[name] {
			out = append(out, name)
		}
	}
	return out
}

var (
	privilegesPattern = regexp.MustCompile(`^no-new-privileges([:=](true|false))?$`)
	logDrivers        = []string{"", "json-file", "local"}
	restartPolicies   = []string{"", "always", "unless-stopped", "on-failure"}
)

func (r Runtime) validate(reject func(field, format string, args ...any), claim func(field, target string)) {
	if !contains(restartPolicies, r.Restart) || r.RestartRetries < 0 {
		reject("restart", "%q is not no, always, unless-stopped, or on-failure[:N]", r.Restart)
	}
	for _, name := range r.CapAdd {
		if !contains(defaultCapabilities, capability(name)) {
			reject("cap_add", "%s goes beyond what the engine gives a container by default; managed services may only take back %s", name, strings.Join(defaultCapabilities, ", "))
		}
	}
	for _, option := range r.SecurityOpt {
		if !privilegesPattern.MatchString(option) {
			reject("security_opt", "%q is not supported; managed services take only no-new-privileges", option)
		}
	}
	if r.Logging != nil && !contains(logDrivers, r.Logging.Driver) {
		reject("logging", "driver %q is not supported; Devtools reads the logs back, so use json-file or local", r.Logging.Driver)
	}
	for _, target := range sortedKeys(r.Tmpfs) {
		claim("tmpfs", target)
	}
}

// mounts lists every directory the spec mounts, by field.
func (s Spec) mounts() map[string]string {
	out := map[string]string{}
	for i, v := range s.Volumes {
		out[path.Clean(v.Target)] = fmt.Sprintf("volumes[%d]", i)
	}
	for target := range s.Runtime.Tmpfs {
		out[path.Clean(target)] = "tmpfs"
	}
	return out
}
