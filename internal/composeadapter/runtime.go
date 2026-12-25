package composeadapter

import (
	"encoding/json"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/dockerspec"
)

// runtimeFields are the service settings the engine applies by itself.
type runtimeFields struct {
	Restart        string            `json:"restart"`
	MemLimit       number            `json:"mem_limit"`
	MemswapLimit   number            `json:"memswap_limit"`
	MemReservation number            `json:"mem_reservation"`
	CPUs           float64           `json:"cpus"`
	PidsLimit      number            `json:"pids_limit"`
	ShmSize        number            `json:"shm_size"`
	Ulimits        map[string]ulimit `json:"ulimits"`
	ReadOnly       bool              `json:"read_only"`
	Tmpfs          []string          `json:"tmpfs"`
	CapAdd         []string          `json:"cap_add"`
	CapDrop        []string          `json:"cap_drop"`
	SecurityOpt    []string          `json:"security_opt"`
	ExtraHosts     []string          `json:"extra_hosts"`
	Init           *bool             `json:"init"`
	StopSignal     string            `json:"stop_signal"`
	StopGrace      string            `json:"stop_grace_period"`
	Logging        *struct {
		Driver  string            `json:"driver"`
		Options map[string]string `json:"options"`
	} `json:"logging"`
	Deploy *struct {
		Resources struct {
			Limits       resources `json:"limits"`
			Reservations resources `json:"reservations"`
		} `json:"resources"`
		// Compose prints an empty placement for every deploy.
		Placement struct{} `json:"placement"`
	} `json:"deploy"`
	// Expose only documents ports; containers on one network reach them all.
	Expose []string `json:"expose"`
}

type resources struct {
	Memory number `json:"memory"`
	// Compose ignores a CPU reservation, which only Swarm applies.
	CPUs float64 `json:"cpus"`
	Pids number  `json:"pids"`
}

// number is an integer that Compose prints as a number or, for sizes, as a
// string of bytes.
type number int64

func (n *number) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	value, err := strconv.ParseInt(strings.Trim(string(data), `"`), 10, 64)
	*n = number(value)
	return err
}

// ulimit is one value for both limits, or a soft and a hard one.
type ulimit struct{ Soft, Hard int64 }

func (u *ulimit) UnmarshalJSON(data []byte) error {
	var single number
	if single.UnmarshalJSON(data) == nil {
		u.Soft, u.Hard = int64(single), int64(single)
		return nil
	}
	var both struct {
		Soft int64 `json:"soft"`
		Hard int64 `json:"hard"`
	}
	err := json.Unmarshal(data, &both)
	u.Soft, u.Hard = both.Soft, both.Hard
	return err
}

func (f runtimeFields) runtime(reject func(field, format string, args ...any)) dockerspec.Runtime {
	r := dockerspec.Runtime{
		Memory: int64(f.MemLimit), MemorySwap: int64(f.MemswapLimit), MemoryReservation: int64(f.MemReservation),
		NanoCPUs: nano(f.CPUs), PidsLimit: int64(f.PidsLimit), ShmSize: int64(f.ShmSize),
		ReadOnly: f.ReadOnly, CapAdd: unescapeAll(f.CapAdd), CapDrop: unescapeAll(f.CapDrop), SecurityOpt: unescapeAll(f.SecurityOpt),
		Init: f.Init, StopSignal: unescape(f.StopSignal),
	}
	policy, retries, limited := strings.Cut(unescape(f.Restart), ":")
	if policy != "no" {
		r.Restart = policy
	}
	if limited {
		var err error
		if r.RestartRetries, err = strconv.Atoi(retries); err != nil {
			reject("restart", "%q has no number of retries", f.Restart)
		}
	}
	if d := f.Deploy; d != nil {
		// Compose refuses a service that sets the same limit both ways to
		// different values.
		limits, reserved := d.Resources.Limits, d.Resources.Reservations
		if limits.Memory != 0 {
			r.Memory = int64(limits.Memory)
		}
		if limits.CPUs != 0 {
			r.NanoCPUs = nano(limits.CPUs)
		}
		if limits.Pids != 0 {
			r.PidsLimit = int64(limits.Pids)
		}
		if reserved.Memory != 0 {
			r.MemoryReservation = int64(reserved.Memory)
		}
	}
	for _, name := range sortedKeys(f.Ulimits) {
		r.Ulimits = append(r.Ulimits, dockerspec.Ulimit{Name: name, Soft: f.Ulimits[name].Soft, Hard: f.Ulimits[name].Hard})
	}
	for _, entry := range f.Tmpfs {
		target, options, _ := strings.Cut(unescape(entry), ":")
		if r.Tmpfs == nil {
			r.Tmpfs = map[string]string{}
		}
		r.Tmpfs[target] = options
	}
	for _, entry := range f.ExtraHosts {
		// Compose prints host=address; the engine reads host:address.
		host, address, ok := strings.Cut(unescape(entry), "=")
		if !ok {
			reject("extra_hosts", "%q is not a host and its address", entry)
			continue
		}
		r.ExtraHosts = append(r.ExtraHosts, host+":"+address)
	}
	if f.StopGrace != "" {
		grace, err := time.ParseDuration(f.StopGrace)
		if err != nil || grace < 0 {
			reject("stop_grace_period", "%q is not a duration", f.StopGrace)
		}
		seconds := int(math.Ceil(grace.Seconds()))
		r.StopSeconds = &seconds
	}
	if l := f.Logging; l != nil {
		r.Logging = &dockerspec.Logging{Driver: unescape(l.Driver)}
		for _, key := range sortedKeys(l.Options) {
			if r.Logging.Options == nil {
				r.Logging.Options = map[string]string{}
			}
			r.Logging.Options[key] = unescape(l.Options[key])
		}
	}
	return r
}

func nano(cpus float64) int64 { return int64(math.Round(cpus * 1e9)) }

// isFile reports a watched path that is a single file now.
func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
