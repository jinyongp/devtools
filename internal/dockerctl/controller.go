// Package dockerctl runs Docker mode services and jobs. It creates every
// container from a spec pinned when the request was prepared, writes a
// creation record before each engine call, and settles a lost response by
// observing the container the record names. It never adopts or deletes a
// resource it has no record of.
package dockerctl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerlaunch"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

// Engine is the part of the Engine API the controller calls.
type Engine interface {
	InspectImage(ctx context.Context, ref string) (dockerengine.Image, error)
	CreateContainer(ctx context.Context, name string, config dockerengine.ContainerConfig) (string, error)
	InspectContainer(ctx context.Context, id string) (dockerengine.Container, error)
	ListContainers(ctx context.Context, labels map[string]string) ([]dockerengine.ContainerSummary, error)
	StartContainer(ctx context.Context, id string) error
	StopContainer(ctx context.Context, id string, timeout time.Duration) error
	WaitContainer(ctx context.Context, id string) (int, error)
	RemoveContainer(ctx context.Context, id string) error
	CopyTo(ctx context.Context, id, path string, archive io.Reader, owned bool) error
	PathExists(ctx context.Context, id, path string) (bool, error)
	Logs(ctx context.Context, id string, tail int, stdout, stderr io.Writer) error
	CreateVolume(ctx context.Context, name string, labels map[string]string) (dockerengine.Volume, error)
	InspectVolume(ctx context.Context, name string) (dockerengine.Volume, error)
	ListVolumes(ctx context.Context, labels map[string]string) ([]dockerengine.Volume, error)
	RemoveVolume(ctx context.Context, name string) error
	InspectNetwork(ctx context.Context, name string) (dockerengine.Network, error)
	ConnectNetwork(ctx context.Context, network, container string) error
	DisconnectNetwork(ctx context.Context, network, container string) error
	Attach(ctx context.Context, id string) (*dockerengine.Attachment, error)
	CopyFrom(ctx context.Context, id, path string) (io.ReadCloser, error)
	Processes(ctx context.Context, id string) ([]string, error)
	Exec(ctx context.Context, id, user string, cmd []string, stdout, stderr io.Writer) (int, error)
	Events(ctx context.Context, labels map[string]string, actions []string, fn func(dockerengine.Event)) error
}

// Failure stops a whole request: the engine cannot be reached, the request
// ID is reused for different input, or the project cannot be prepared.
type Failure struct {
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Next    []string `json:"next,omitempty"`
}

func (f *Failure) Error() string { return f.Message }

// Controller manages the containers of one Compose project on one engine.
type Controller struct {
	Engine   Engine
	Store    Store
	Project  string
	EngineID string
	// Workspace is the read-only checkout the sources are copied from.
	Workspace string
	// Checkout is where Workspace is on the engine's host; empty asks the
	// engine what it mounted there.
	Checkout string
	// Guide is the in-container command prefix for guidance:
	// docker compose -p <project> exec devtools dvt.
	Guide []string
	// StopTimeout is how long a stop waits before the engine kills.
	StopTimeout time.Duration
	// ReadyTimeout bounds waiting for a service without a healthcheck
	// budget of its own.
	ReadyTimeout time.Duration
	Now          func() time.Time
	// Lock serializes changes to the store. Controllers that share a store,
	// such as one made after the engine changed, share it; nil uses a lock
	// of this controller's own.
	Lock *sync.Mutex
	// Resolve, when set, picks Store for each call: under the lock for a
	// call that changes records, and without changing anything otherwise.
	Resolve func(write bool) (Store, error)
	// Launcher is the Devtools binary that services receiving values start
	// through; empty means this executable.
	Launcher string
	// Inputs keeps what this control service delivered; controllers of one
	// service share it.
	Inputs *Inputs
	// Targets maps each Compose target of devtools.toml to its service as
	// they are now, so a container started before its command was renamed is
	// found under the new name.
	Targets map[string]string

	own sync.Mutex
}

// resolve sets Store from Resolve.
func (c *Controller) resolve(write bool) error {
	if c.Resolve == nil {
		return nil
	}
	s, err := c.Resolve(write)
	if err != nil {
		return err
	}
	c.Store = s
	return nil
}

func (c *Controller) mu() *sync.Mutex {
	if c.Lock != nil {
		return c.Lock
	}
	return &c.own
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Controller) guide(args ...string) []string {
	return append(append([]string{}, c.Guide...), args...)
}

// again is the command that runs an execution's service or job anew, under
// the name devtools.toml has for it now. A service devtools.toml no longer
// names can only be stopped.
func (c *Controller) again(e *Execution, options ...string) []string {
	name := c.named(e)
	if name == "" {
		return c.guide("project", "down", e.Command)
	}
	if e.Kind == dockerspec.KindJob {
		// run takes its options before the command.
		return c.guide(append(append([]string{"run"}, options...), name)...)
	}
	return c.guide(append([]string{"project", "up", name}, options...)...)
}

// named is the command devtools.toml has for an execution's service now, or
// empty when it has none. An unreadable file leaves the recorded one.
func (c *Controller) named(e *Execution) string {
	if c.Targets == nil || c.Targets[e.Command] == e.Service {
		return e.Command
	}
	for _, command := range slices.Sorted(maps.Keys(c.Targets)) {
		if c.Targets[command] == e.Service {
			return command
		}
	}
	return ""
}

// runs reports whether command names e: the command that started it, or the
// one that targets its service since that command was renamed or removed.
func (c *Controller) runs(command string, e Execution) bool {
	return e.Command == command || c.Targets[command] == e.Service && c.Targets[e.Command] != e.Service
}

// profileLabel is the OwnerProfile value of this controller's resources;
// empty for a lone store.
func (c *Controller) profileLabel() string {
	if c.Store.Identity.Profile == "" {
		return ""
	}
	return c.Store.Identity.Key()
}

// ownLabel accepts this profile's OwnerProfile value, including the one
// under its name from before it stored its first value.
func (c *Controller) ownLabel(value string) bool {
	return value == c.profileLabel() || (value != "" && value == Identity{Profile: c.Store.Identity.Profile}.Key())
}

// earlier reports that another profile's records belong to an earlier copy
// of this profile, such as one a backup restore replaced.
func (c *Controller) earlier(other Identity) bool {
	return other.Profile == c.Store.Identity.Profile
}

// foreign explains a resource that another profile's records name.
func (c *Controller) foreign(other Identity) string {
	if c.earlier(other) {
		return "was recorded by an earlier copy of profile " + c.Store.Identity.Display() + ", such as one a backup restore replaced"
	}
	return "was recorded by Devtools profile " + other.Display()
}

// Prepared is a request's input, read once from the project when the
// request is new: the spec of every managed service by service name and the
// command that targets it.
type Prepared struct {
	Specs    map[string]dockerspec.Spec
	Commands map[string]string
}

// Request asks to start, restart, or stop commands, or to run a job.
type Request struct {
	Op         string   `json:"op"`
	RequestID  string   `json:"request_id"`
	Commands   []string `json:"commands"`
	NewVolumes []string `json:"new_volumes,omitempty"`
	// ReadyTimeout replaces the readiness wait derived from the healthcheck.
	ReadyTimeout time.Duration `json:"ready_timeout,omitempty"`
	// Inputs holds, per Compose service, the values the devtools service
	// prepared for the services this request may start. They are delivered
	// and kept in memory only, and do not take part in the fingerprint: a
	// resent request carries the values as they are now.
	Inputs map[string]dockerlaunch.Input `json:"-"`
}

// Item is the outcome for one command or a dependency it needed.
type Item struct {
	Command     string   `json:"command"`
	Service     string   `json:"service"`
	Status      string   `json:"status"`
	Changed     bool     `json:"changed"`
	ExecutionID string   `json:"execution_id,omitempty"`
	ContainerID string   `json:"container_id,omitempty"`
	ExitCode    *int     `json:"exit_code,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	Next        []string `json:"next,omitempty"`
	// Dependency marks a service started because a requested command needs it.
	Dependency bool     `json:"dependency,omitempty"`
	Logs       *JobLogs `json:"logs,omitempty"`
}

// Item statuses.
const (
	StatusStarted  = "started"
	StatusReplaced = "replaced"
	StatusRunning  = "running"
	StatusStopped  = "stopped"
	StatusAbsent   = "not_running"
	StatusExited   = "exited"
	StatusHeld     = "held"
	StatusFailed   = "failed"
)

// Result answers a request. Replayed is set when a finished request ID is
// sent again.
type Result struct {
	Op        string `json:"op"`
	RequestID string `json:"request_id"`
	Project   string `json:"project"`
	Items     []Item `json:"items"`
	Replayed  bool   `json:"replayed"`
}

func fingerprint(r Request) string {
	commands := append([]string{}, r.Commands...)
	volumes := append([]string{}, r.NewVolumes...)
	sort.Strings(volumes)
	data, _ := json.Marshal([]any{r.Op, commands, volumes, r.ReadyTimeout})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// engineFailure turns an unanswered engine call into the engine condition
// the readiness check explains.
func (c *Controller) engineFailure(err error) error {
	if dockerengine.Unreachable(err) {
		return &Failure{Code: "engine_unreachable", Message: "The Docker engine did not answer: " + oneLine(err.Error()), Next: c.guide("docker", "serve", "check")}
	}
	return err
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// Apply runs an up, restart, down, or run request. prepare reads the
// project for a request ID the controller has not seen, and again for a
// known ID only while some of its executions have had no engine effect;
// everything that reached the engine resumes from its recorded spec.
func (c *Controller) Apply(ctx context.Context, r Request, prepare func(context.Context) (Prepared, error)) (Result, error) {
	c.mu().Lock()
	defer c.mu().Unlock()
	result := Result{Op: r.Op, RequestID: r.RequestID, Project: c.Project, Items: []Item{}}
	if err := c.resolve(true); err != nil {
		return result, err
	}
	if !ValidRequestID(r.RequestID) {
		return result, &Failure{Code: "invalid_request", Message: "request ID must be a lowercase UUID"}
	}
	switch r.Op {
	case "up", "restart", "down", "run":
	default:
		return result, &Failure{Code: "invalid_request", Message: "unknown operation " + r.Op}
	}
	// down without commands stops everything that runs.
	if len(r.Commands) == 0 && r.Op != "down" || r.Op == "run" && len(r.Commands) != 1 {
		return result, &Failure{Code: "invalid_request", Message: "name the command(s) to " + r.Op}
	}
	print := fingerprint(r)
	receipt, known, err := c.Store.Receipt(r.RequestID)
	if err != nil {
		return result, err
	}
	if known && receipt.Fingerprint != print {
		return result, &Failure{Code: "request_conflict", Message: "Request ID " + r.RequestID + " was used for a different request; send it again without --request-id for a new one"}
	}
	if known && receipt.Done {
		if err := json.Unmarshal(receipt.Result, &result); err != nil {
			return result, err
		}
		result.Replayed = true
		return result, nil
	}
	state, err := c.Store.Project(c.Project, c.EngineID)
	if err != nil {
		return result, err
	}
	if r.Op != "down" {
		// down reports the jobs it settles itself.
		if err := c.settleJobs(ctx, &state, r.RequestID); err != nil {
			return result, err
		}
	}
	if r.Op == "down" {
		if !known {
			receipt = Receipt{RequestID: r.RequestID, Fingerprint: print, Op: r.Op, CreatedAt: c.now()}
		} else if len(receipt.Result) > 0 {
			// Interrupted: what it stopped before stays in the result.
			if err := json.Unmarshal(receipt.Result, &result); err != nil {
				return result, err
			}
		}
		known = true
		err = c.down(ctx, &state, r, &result.Items, func() error {
			data, err := json.Marshal(result)
			if err != nil {
				return err
			}
			receipt.Result = data
			return c.Store.SaveReceipt(receipt)
		})
	} else {
		if !known {
			if receipt, err = c.plan(ctx, &state, r, print, prepare); err == nil {
				err = c.Store.SaveReceipt(receipt)
			}
		} else {
			receipt, err = c.reprepare(ctx, &state, r, print, receipt, prepare)
		}
		if err != nil {
			return result, err
		}
		result.Items, err = c.run(ctx, &state, r, receipt)
		if err == nil {
			err = c.followDBAuth(ctx, &state, r, result.Items)
		}
	}
	if err != nil {
		return result, err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return result, err
	}
	if !known {
		receipt = Receipt{RequestID: r.RequestID, Fingerprint: print, Op: r.Op, CreatedAt: c.now(), Executions: receipt.Executions}
	}
	receipt.Done, receipt.Result = true, data
	return result, c.Store.SaveReceipt(receipt)
}

// plan pins the specs of the requested commands and of the dependencies
// they need that are not already running, and records one execution for
// each before any container exists. The caller saves the receipt.
func (c *Controller) plan(ctx context.Context, state *ProjectState, r Request, print string, prepare func(context.Context) (Prepared, error)) (Receipt, error) {
	input, err := prepare(ctx)
	if err != nil {
		return Receipt{}, err
	}
	services := map[string]string{}
	for service, command := range input.Commands {
		services[command] = service
	}
	var order []string
	seen := map[string]bool{}
	var visit func(service string, requested bool) error
	visit = func(service string, requested bool) error {
		if seen[service] {
			return nil
		}
		seen[service] = true
		spec, ok := input.Specs[service]
		if !ok {
			return &Failure{Code: "compose_rejected", Message: "Compose service " + service + " is not a managed service", Next: c.guide("docker", "serve", "check")}
		}
		for _, dep := range spec.DependsOn {
			if err := visit(dep.Service, false); err != nil {
				return err
			}
		}
		if !requested {
			if current, ok := state.Services[service]; ok {
				e, found, err := c.Store.Execution(current)
				if err != nil {
					return err
				}
				if found {
					if alive, err := c.alive(ctx, e); err != nil || alive {
						return err
					}
				}
			}
		}
		order = append(order, service)
		return nil
	}
	for _, command := range r.Commands {
		service, ok := services[command]
		if !ok {
			return Receipt{}, &Failure{Code: "command_not_found", Message: command + " is not a Compose target in devtools.toml", Next: c.guide("docker", "serve", "check")}
		}
		if err := visit(service, true); err != nil {
			return Receipt{}, err
		}
	}
	requested := map[string]bool{}
	for _, command := range r.Commands {
		requested[services[command]] = true
	}
	// Every service that receives values needs its input before anything is
	// recorded.
	for _, service := range order {
		spec := input.Specs[service]
		in, ok := r.Inputs[service]
		if in.Select.Inject {
			// An explicit --env injects values whatever the command declares.
			spec.Values.Inject = true
			input.Specs[service] = spec
		}
		if spec.NeedsInput() {
			next := c.guide("project", "up", input.Commands[service])
			if r.Op == "run" && requested[service] {
				next = c.guide("run", input.Commands[service])
			}
			if !ok {
				return Receipt{}, &Failure{Code: "input_missing", Message: service + " receives profile values, and the request carries none; send it from the devtools service", Next: next}
			}
			if missing := absent(spec, in); missing != "" {
				return Receipt{}, &Failure{Code: "input_missing", Message: service + " now needs " + missing + ", which was added after this request read the project; run it again", Next: next}
			}
			if err := CheckInput(service, in); err != nil {
				return Receipt{}, &Failure{Code: "input_too_large", Message: err.Error()}
			}
			if rejection := spec.LauncherRejection(); rejection != nil {
				return Receipt{}, &Failure{Code: "compose_rejected", Message: rejection.Error()}
			}
		}
	}
	receipt := Receipt{RequestID: r.RequestID, Fingerprint: print, Op: r.Op, CreatedAt: c.now()}
	for _, service := range order {
		id := ExecutionID(r.RequestID, service)
		if e, found, err := c.Store.Execution(id); err != nil {
			return Receipt{}, err
		} else if found {
			// Recorded before an interruption that came ahead of the receipt.
			if c.pin(&e, input, r) {
				if err := c.Store.SaveExecution(e); err != nil {
					return Receipt{}, err
				}
			}
		} else {
			spec := input.Specs[service]
			spec.Engine = c.EngineID
			kind := dockerspec.KindService
			if r.Op == "run" && requested[service] {
				kind = dockerspec.KindJob
			}
			spec.Kind = kind
			e := Execution{ID: id, RequestID: r.RequestID, Command: input.Commands[service], Service: service, Kind: kind, Spec: spec, Name: containerName(c.Project, service, r.RequestID, kind), Phase: PhasePreparing, CreatedAt: c.now(), ReadyTimeout: r.ReadyTimeout, Input: inputRecord(spec, r)}
			if !requested[service] {
				e.Reason = "dependency"
			}
			if err := c.Store.SaveExecution(e); err != nil {
				return Receipt{}, err
			}
		}
		receipt.Executions = append(receipt.Executions, id)
	}
	return receipt, nil
}

// absent names a secret file or binding of a spec that its input lacks.
func absent(spec dockerspec.Spec, in dockerlaunch.Input) string {
	for _, secret := range spec.Secrets {
		if !slices.ContainsFunc(in.Files, func(f dockerlaunch.File) bool { return f.Target == secret.Target }) {
			return "secret file " + secret.Target
		}
	}
	for _, name := range slices.Sorted(maps.Keys(spec.Values.Bind)) {
		if !slices.ContainsFunc(in.Env, func(pair string) bool { return strings.HasPrefix(pair, name+"=") }) {
			return "binding " + name
		}
	}
	return ""
}

// untouched reports whether an execution has had no engine effect yet: no
// create was sent, so its spec can still change.
func untouched(e Execution) bool {
	return e.Phase == PhasePreparing && e.ContainerID == "" && e.Intent == ""
}

// pin takes the current spec for an execution that has had no effect, so a
// retried request runs the project as it is now rather than as it was read
// before an interruption.
func (c *Controller) pin(e *Execution, input Prepared, r Request) bool {
	spec, ok := input.Specs[e.Service]
	if !ok || !untouched(*e) {
		return false
	}
	spec.Engine, spec.Kind = c.EngineID, e.Kind
	e.Spec, e.Volumes, e.Empty, e.Input = spec, nil, nil, inputRecord(spec, r)
	return true
}

// inputRecord records the version of the input a spec receives.
func inputRecord(spec dockerspec.Spec, r Request) *InputRecord {
	if !spec.NeedsInput() {
		return nil
	}
	in := r.Inputs[spec.Service]
	return &InputRecord{Version: in.Version, Select: in.Select, Secret: len(in.Patterns) > 0, Sources: in.Sources, Proxies: in.Proxies}
}

// reprepare plans a resumed request again from the project as it is now
// while some of its executions have had no engine effect, so a changed
// dependency is started first just as for a new request. Executions that
// reached the engine keep their spec and settle first. When the project
// cannot be read, the request continues as recorded.
func (c *Controller) reprepare(ctx context.Context, state *ProjectState, r Request, print string, receipt Receipt, prepare func(context.Context) (Prepared, error)) (Receipt, error) {
	var touched []string
	pending := false
	for _, id := range receipt.Executions {
		e, found, err := c.Store.Execution(id)
		if err != nil {
			return receipt, err
		}
		if found && untouched(e) {
			pending = true
		} else {
			touched = append(touched, id)
		}
	}
	if !pending {
		return receipt, nil
	}
	fresh, err := c.plan(ctx, state, r, print, prepare)
	if err != nil {
		var f *Failure
		if errors.As(err, &f) {
			return receipt, nil
		}
		return receipt, err
	}
	planned := map[string]bool{}
	for _, id := range fresh.Executions {
		planned[id] = true
	}
	var executions []string
	for _, id := range touched {
		if !planned[id] {
			executions = append(executions, id)
		}
	}
	fresh.Executions = append(executions, fresh.Executions...)
	fresh.CreatedAt = receipt.CreatedAt
	return fresh, c.Store.SaveReceipt(fresh)
}

func containerName(project, service, request string, kind dockerspec.Kind) string {
	role := "svc"
	if kind == dockerspec.KindJob {
		role = "run"
	}
	return "dvt-" + project + "-" + service + "-" + role + "-" + strings.ReplaceAll(request, "-", "")
}

// alive reports whether a recorded service container is running now.
func (c *Controller) alive(ctx context.Context, e Execution) (bool, error) {
	if e.ContainerID == "" {
		return false, nil
	}
	ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
	if err != nil && !dockerengine.IsNotFound(err) {
		return false, c.engineFailure(err)
	}
	return err == nil && ctr.State.Running, nil
}

// run carries every execution of the receipt forward in dependency order.
// A dependency that does not become ready holds the services after it.
func (c *Controller) run(ctx context.Context, state *ProjectState, r Request, receipt Receipt) ([]Item, error) {
	var items []Item
	failed := map[string]string{}
	remedies := map[string][]string{}
	for _, id := range receipt.Executions {
		e, found, err := c.Store.Execution(id)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("execution %s of request %s is missing from the controller state", id, r.RequestID)
		}
		item := Item{Command: e.Command, Service: e.Service, ExecutionID: e.ID, Dependency: e.Reason == "dependency"}
		blocked, culprit := "", ""
		for _, dep := range e.Spec.DependsOn {
			if reason, bad := failed[dep.Service]; bad {
				blocked, culprit = fmt.Sprintf("held because %s did not start: %s", dep.Service, reason), dep.Service
				break
			}
			if err := c.waitDependency(ctx, state, dep); err != nil {
				if _, ok := err.(*Failure); ok {
					return nil, err
				}
				if ctx.Err() != nil {
					// Interrupted: the same request waits again.
					return nil, ctx.Err()
				}
				blocked, culprit = fmt.Sprintf("held because %s is not %s: %s", dep.Service, strings.TrimPrefix(dep.Condition, "service_"), err.Error()), dep.Service
				break
			}
		}
		if blocked != "" && e.ContainerID == "" {
			e.Phase, e.Reason = PhaseFailed, blocked
			if err := c.Store.SaveExecution(e); err != nil {
				return nil, err
			}
			item.Status, item.Reason = StatusHeld, blocked
			// The step that unblocks the dependency unblocks this service;
			// without one, its output explains why it is not ready.
			if next, ok := remedies[culprit]; ok && len(next) > 0 {
				item.Next = next
			} else if command := c.commandOf(state, receipt, culprit); command != "" {
				item.Next = c.guide("project", "logs", command)
			}
			failed[e.Service], remedies[e.Service] = blocked, item.Next
			items = append(items, item)
			continue
		}
		if e.Phase == PhaseFailed && e.ContainerID == "" && e.Reason != "dependency" && strings.HasPrefix(e.Reason, "held because") {
			// Held earlier in this request; report it the same way again.
			item.Status, item.Reason = StatusHeld, e.Reason
			failed[e.Service] = e.Reason
			items = append(items, item)
			continue
		}
		var outcome Item
		if e.Kind == dockerspec.KindJob {
			outcome, err = c.job(ctx, state, &e, r)
		} else {
			outcome, err = c.service(ctx, state, &e, r)
		}
		if err != nil {
			return nil, err
		}
		outcome.Command, outcome.Service, outcome.ExecutionID, outcome.Dependency = e.Command, e.Service, e.ID, item.Dependency
		if outcome.Status == StatusHeld || outcome.Status == StatusFailed {
			failed[e.Service], remedies[e.Service] = outcome.Reason, outcome.Next
		}
		items = append(items, outcome)
	}
	return items, nil
}

// commandOf names the devtools.toml command of a service, from this
// request's executions or the service's current one.
func (c *Controller) commandOf(state *ProjectState, receipt Receipt, service string) string {
	ids := append([]string{}, receipt.Executions...)
	if id, ok := state.Services[service]; ok {
		ids = append(ids, id)
	}
	for _, id := range ids {
		if e, found, err := c.Store.Execution(id); err == nil && found && e.Service == service {
			return e.Command
		}
	}
	return ""
}

// waitDependency waits for the current container of a dependency to meet
// its depends_on condition.
func (c *Controller) waitDependency(ctx context.Context, state *ProjectState, dep dockerspec.Dependency) error {
	id, ok := state.Services[dep.Service]
	if !ok {
		return fmt.Errorf("it has no running container")
	}
	e, found, err := c.Store.Execution(id)
	if err != nil || !found {
		return fmt.Errorf("its record is missing")
	}
	return c.ready(ctx, e, dep.Condition)
}

// ready waits until the container meets condition: service_started,
// service_healthy, or service_completed_successfully.
func (c *Controller) ready(ctx context.Context, e Execution, condition string) error {
	budget := c.readyBudget(e.Spec)
	if e.ReadyTimeout > 0 {
		budget = e.ReadyTimeout
	}
	deadline := time.Now().Add(budget)
	for {
		ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
		if dockerengine.IsNotFound(err) {
			return fmt.Errorf("container %s was removed outside Devtools", short(e.ContainerID))
		}
		if err != nil {
			return c.engineFailure(err)
		}
		running := ctr.Up()
		switch {
		case ctr.State.Restarting:
			// Its restart policy starts it again, which may be all it needs,
			// such as when it came up before what it connects to.
		case condition == "service_completed_successfully":
			if !running && ctr.State.Status == "exited" {
				if ctr.State.ExitCode == 0 {
					return nil
				}
				return errors.New(ctr.Exit())
			}
		case condition == "service_healthy":
			if !running && ctr.State.Status != "created" {
				return errors.New(ctr.Exit())
			}
			switch ctr.Health() {
			case "healthy":
				return nil
			case "unhealthy":
				return fmt.Errorf("its healthcheck reports unhealthy")
			case "":
				return fmt.Errorf("it has no healthcheck")
			}
		default:
			// A service that already finished with code 0 did start, as a
			// one-shot service that others wait on to complete does.
			if running || ctr.State.Status == "exited" && ctr.State.ExitCode == 0 && !ctr.Started().IsZero() {
				return nil
			}
			if ctr.State.Status != "created" {
				return errors.New(ctr.Exit())
			}
		}
		if time.Now().After(deadline) {
			if ctr.State.Restarting {
				return fmt.Errorf("not ready within %s: it keeps restarting and last %s", budget.Round(time.Second), ctr.Exit())
			}
			return fmt.Errorf("not ready within %s", budget.Round(time.Second))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// readyBudget allows the whole Compose healthcheck schedule to run out.
func (c *Controller) readyBudget(spec dockerspec.Spec) time.Duration {
	budget := c.ReadyTimeout
	if budget == 0 {
		budget = 2 * time.Minute
	}
	if h := spec.Ready; spec.Healthy() {
		interval := duration(h.Interval, 30*time.Second)
		timeout := duration(h.Timeout, 30*time.Second)
		retries := h.Retries
		if retries == 0 {
			retries = 3
		}
		if need := duration(h.StartPeriod, 0) + time.Duration(retries+1)*(interval+timeout); need > budget {
			budget = need
		}
	}
	return budget
}

func duration(s string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return fallback
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func (c *Controller) save(e *Execution, intent string) error {
	e.Intent = intent
	if intent != "" {
		at := c.now()
		e.IntentAt = &at
	} else {
		e.IntentAt = nil
	}
	return c.Store.SaveExecution(*e)
}

// service creates, fills, and starts one service container, replacing the
// service's current container.
func (c *Controller) service(ctx context.Context, state *ProjectState, e *Execution, r Request) (Item, error) {
	item := Item{}
	// The execution being replaced is the current one until this execution
	// starts: another request may have replaced it while this one waited for
	// a retry. After start this execution is the current one, so the recorded
	// value still names the one to remove.
	if e.Phase == PhasePreparing || e.Phase == PhaseCreated {
		if id, ok := state.Services[e.Service]; ok && id != e.ID && id != e.PreviousID {
			e.PreviousID = id
			if err := c.Store.SaveExecution(*e); err != nil {
				return item, err
			}
		}
	}
	var previous *Execution
	if e.PreviousID != "" {
		p, found, err := c.Store.Execution(e.PreviousID)
		if err != nil {
			return item, err
		}
		if found {
			previous = &p
		}
	}
	if e.Phase == PhaseFailed || e.Phase == PhaseRemovedOutside {
		// Settled earlier in this request: report it as recorded.
		return Item{Status: StatusFailed, ContainerID: e.ContainerID, Reason: e.Reason, Next: c.again(e)}, nil
	}
	if e.Removed && state.Services[e.Service] != e.ID {
		// A later request removed this one's container when it replaced or
		// stopped the service; it no longer runs this request.
		return Item{Status: StatusFailed, ContainerID: e.ContainerID, Reason: "a later request replaced or stopped " + e.Service + ", and Devtools removed this request's container " + short(e.ContainerID), Next: c.again(e)}, nil
	}
	if e.ContainerID == "" {
		if err := c.sweep(ctx, e.Service, e.ID, e.PreviousID, state.Services[e.Service]); err != nil {
			return item, err
		}
		if held, err := c.networks(ctx, e); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return item, err
		}
		// Overlap comes first, so a held start leaves no empty volume behind.
		if held, err := c.overlap(ctx, e); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return item, err
		}
		if held, err := c.volumes(ctx, state, e, r); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return item, err
		}
		if held, err := c.create(ctx, e); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return item, err
		}
	}
	if e.Phase == PhaseCreated {
		if held, err := c.fill(ctx, e); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return item, err
		}
		interrupts := false
		if previous != nil {
			var err error
			if interrupts, err = c.alive(ctx, *previous); err != nil {
				return item, err
			}
			if err := c.stop(ctx, previous, PhaseStopped); err != nil {
				return item, err
			}
		}
		if held, err := c.start(ctx, state, e, r); err != nil || held != nil {
			if held != nil {
				if interrupts {
					held.Changed = true
					held.Reason += "; container " + short(previous.ContainerID) + " that ran before is stopped"
					e.Reason = held.Reason
					if saveErr := c.Store.SaveExecution(*e); err == nil {
						err = saveErr
					}
				}
				return *held, err
			}
			return item, err
		}
	}
	// The new container runs now, ready or not; the stopped one it replaced
	// goes, so no container of this service is left behind.
	if previous != nil && previous.ContainerID != "" && !previous.Removed && previous.Phase != PhaseRemovedOutside {
		if err := c.stop(ctx, previous, PhaseStopped); err != nil {
			return item, err
		}
		if previous.Phase != PhaseRemovedOutside {
			if err := c.remove(ctx, previous); err != nil {
				return item, err
			}
		}
	}
	// Replaced means Devtools stopped a container of its own for this one;
	// one already removed outside Devtools was not replaced.
	status := StatusStarted
	if previous != nil && previous.ContainerID != "" && previous.Phase != PhaseRemovedOutside {
		status = StatusReplaced
	}
	condition := "service_started"
	if e.Spec.Healthy() {
		condition = "service_healthy"
	}
	if err := c.ready(ctx, *e, condition); err != nil {
		var f *Failure
		if errors.As(err, &f) || ctx.Err() != nil {
			return item, err
		}
		e.Phase, e.Reason = PhaseFailed, e.Service+" started but is not ready: "+err.Error()
		if err := c.save(e, ""); err != nil {
			return item, err
		}
		return Item{Status: StatusFailed, ContainerID: e.ContainerID, Reason: e.Reason, Changed: true, Next: c.guide("project", "logs", e.Command)}, nil
	}
	return Item{Status: status, Changed: true, ContainerID: e.ContainerID}, nil
}

// unfinished reports an execution whose container exists, or may exist
// because the answer to its create was lost.
func unfinished(e Execution) bool {
	return !e.Removed && e.Phase != PhaseRemovedOutside && (e.ContainerID != "" || e.Intent == "create")
}

// made reports whether the container is the one e asked the engine for.
func (c *Controller) made(ctr dockerengine.Container, e *Execution) bool {
	labels := ctr.Config.Labels
	return labels[dockerspec.OwnerRequest] == e.RequestID && labels[dockerspec.OwnerService] == e.Service && c.ownLabel(labels[dockerspec.OwnerProfile])
}

// observeCreate settles a create whose answer was lost and reports whether
// e has a container.
func (c *Controller) observeCreate(ctx context.Context, e *Execution) (bool, error) {
	if e.ContainerID != "" {
		return true, nil
	}
	ctr, err := c.Engine.InspectContainer(ctx, e.Name)
	if dockerengine.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, c.engineFailure(err)
	}
	if !c.made(ctr, e) {
		return false, nil
	}
	e.ContainerID, e.Phase = ctr.ID, PhaseCreated
	return true, c.save(e, "")
}

// sweep stops and removes the service containers of a service that earlier
// requests recorded but did not finish removing, such as one replaced by a
// start that was interrupted, so they neither linger nor hold the service.
// Those in keep stay.
func (c *Controller) sweep(ctx context.Context, service string, keep ...string) error {
	executions, err := c.Store.Executions()
	if err != nil {
		return err
	}
	for i := range executions {
		old := &executions[i]
		if old.Service != service || old.Kind != dockerspec.KindService || !unfinished(*old) || contains(keep, old.ID) {
			continue
		}
		if found, err := c.observeCreate(ctx, old); err != nil {
			return err
		} else if !found {
			continue
		}
		if err := c.stop(ctx, old, PhaseStopped); err != nil {
			return err
		}
		if old.Phase == PhaseRemovedOutside {
			continue
		}
		if err := c.remove(ctx, old); err != nil {
			return err
		}
	}
	return nil
}

// volumes resolves each Compose volume to the Devtools volume recorded for
// the project, creating one when none is recorded. A recorded volume that
// is gone holds the request until the user accepts a new one.
func (c *Controller) volumes(ctx context.Context, state *ProjectState, e *Execution, r Request) (*Item, error) {
	if e.Volumes == nil {
		e.Volumes = map[string]string{}
	}
	for _, v := range e.Spec.Volumes {
		if v.Type == "bind" {
			if held, err := c.folder(ctx, state, e, v); err != nil || held != nil {
				return held, err
			}
			continue
		}
		// A volume without a name is the container's own and goes with it.
		if v.Type != "volume" || v.Name == "" || e.Volumes[v.Name] != "" {
			continue
		}
		if rec, ok := state.Volumes[v.Name]; ok {
			volume, err := c.Engine.InspectVolume(ctx, rec.Name)
			switch {
			case err == nil && volume.Labels[dockerspec.OwnerRequest] == rec.RequestID:
				e.Volumes[v.Name] = rec.Name
				if rec.Pending {
					rec.Pending = false
					state.Volumes[v.Name] = rec
					if err := c.Store.SaveProject(*state); err != nil {
						return nil, err
					}
				}
				continue
			case err != nil && !dockerengine.IsNotFound(err):
				return nil, c.engineFailure(err)
			case rec.Pending || rec.RequestID == e.RequestID:
				// Its create never succeeded, so no data is lost: create it
				// below.
			case !contains(r.NewVolumes, v.Name):
				reason := fmt.Sprintf("volume %s (%s) recorded for %s is gone, with the data it held", v.Name, rec.Name, e.Service)
				e.Phase, e.Reason = PhaseFailed, reason
				if err := c.save(e, ""); err != nil {
					return nil, err
				}
				return &Item{Status: StatusHeld, Reason: reason, Next: c.guide("project", "up", e.Command, "--new-volume", v.Name)}, nil
			}
		}
		name, err := dockerspec.VolumeName(c.Project, v.Name, e.RequestID)
		if err != nil {
			return nil, err
		}
		rec := VolumeRecord{Key: v.Name, Name: name, RequestID: e.RequestID, CreatedAt: c.now(), Pending: true}
		state.Volumes[v.Name] = rec
		if err := c.Store.SaveProject(*state); err != nil {
			return nil, err
		}
		labels := dockerspec.VolumeLabels(c.EngineID, c.Project, v.Name, e.RequestID)
		if profile := c.profileLabel(); profile != "" {
			labels[dockerspec.OwnerProfile] = profile
		}
		volume, err := c.Engine.CreateVolume(ctx, name, labels)
		if err != nil {
			return nil, c.engineFailure(err)
		}
		for key, value := range labels {
			if key == dockerspec.OwnerProfile && c.ownLabel(volume.Labels[key]) {
				continue
			}
			if volume.Labels[key] != value {
				return nil, fmt.Errorf("volume %s exists with labels Devtools did not set", name)
			}
		}
		rec.Pending = false
		state.Volumes[v.Name] = rec
		if err := c.Store.SaveProject(*state); err != nil {
			return nil, err
		}
		e.Volumes[v.Name] = name
	}
	if slices.ContainsFunc(e.Spec.Volumes, func(v dockerspec.Volume) bool { return v.Type == "bind" }) {
		if err := c.Store.SaveProject(*state); err != nil {
			return nil, err
		}
	}
	return nil, c.Store.SaveExecution(*e)
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// networks holds an execution whose network Compose has not created, or
// that is another project's: its names would resolve there.
func (c *Controller) networks(ctx context.Context, e *Execution) (*Item, error) {
	for _, n := range e.Spec.Networks {
		network, err := c.Engine.InspectNetwork(ctx, n.Name)
		reason := ""
		switch {
		case n.External && dockerengine.IsNotFound(err):
			return &Item{Status: StatusHeld, Reason: fmt.Sprintf("external network %s does not exist; create it, or start the project that does", n.Name), Next: []string{"docker", "network", "create", n.Name}}, nil
		case n.External && err == nil:
			continue
		case dockerengine.IsNotFound(err):
			reason = fmt.Sprintf("Compose network %s does not exist; Compose creates it when a service on it starts", n.Name)
		case err != nil:
			return nil, c.engineFailure(err)
		case network.Labels[dockerspec.LabelProject] != c.Project:
			owner := "was not created by Compose"
			if other := network.Labels[dockerspec.LabelProject]; other != "" {
				owner = "belongs to Compose project " + other
			}
			reason = fmt.Sprintf("network %s %s; give this project's network another name in the Compose file", n.Name, owner)
		default:
			continue
		}
		return &Item{Status: StatusHeld, Reason: reason, Next: []string{"docker", "compose", "-p", c.Project, "up", "-d", "--wait"}}, nil
	}
	return nil, nil
}

// overlap holds a service when a container Devtools has no record of uses
// its name on one of its networks or carries its Compose service labels:
// Docker DNS would split requests between the two.
func (c *Controller) overlap(ctx context.Context, e *Execution) (*Item, error) {
	// Every container Devtools recorded is its own; only those count as
	// unrecorded that no record names.
	ours := map[string]bool{}
	executions, err := c.Store.Executions()
	if err != nil {
		return nil, err
	}
	for _, x := range executions {
		if x.ContainerID != "" {
			ours[x.ContainerID] = true
		}
	}
	elsewhere, err := c.Store.Elsewhere()
	if err != nil {
		return nil, err
	}
	hold := func(id, why string) (*Item, error) {
		reason := fmt.Sprintf("container %s %s and Devtools has no record of it", short(id), why)
		if profile, ok := elsewhere.Containers[id]; ok {
			reason = fmt.Sprintf("container %s %s and %s", short(id), why, c.foreign(profile))
		}
		e.Reason = reason
		if err := c.Store.SaveExecution(*e); err != nil {
			return nil, err
		}
		return &Item{Status: StatusHeld, Reason: reason, Next: []string{"docker", "container", "rm", "-f", "-v", id}}, nil
	}
	for _, n := range e.Spec.Networks {
		network, err := c.Engine.InspectNetwork(ctx, n.Name)
		if err != nil {
			return nil, c.engineFailure(err)
		}
		ids := make([]string, 0, len(network.Containers))
		for id := range network.Containers {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if ours[id] {
				continue
			}
			ctr, err := c.Engine.InspectContainer(ctx, id)
			if dockerengine.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, c.engineFailure(err)
			}
			// DNSNames also has the container's own name.
			endpoint := ctr.NetworkSettings.Networks[n.Name]
			for _, alias := range slices.Concat(endpoint.Aliases, endpoint.DNSNames) {
				if alias != e.Service && !contains(n.Aliases, alias) {
					continue
				}
				if other := ctr.Config.Labels[dockerspec.LabelProject]; n.External && other != c.Project {
					// Someone else's, so not to be removed from here.
					who := "container " + short(ctr.ID)
					if other != "" {
						who = "service " + ctr.Config.Labels[dockerspec.LabelService] + " of Compose project " + other
					}
					e.Reason = fmt.Sprintf("%s also answers to %s on external network %s, so requests to that name would reach either; rename one of the services or take one off the network, then start again", who, alias, n.Name)
					return &Item{Status: StatusHeld, Reason: e.Reason, Next: c.again(e)}, c.Store.SaveExecution(*e)
				}
				return hold(ctr.ID, fmt.Sprintf("answers to %s on network %s", alias, n.Name))
			}
		}
	}
	list, err := c.Engine.ListContainers(ctx, map[string]string{dockerspec.LabelProject: c.Project, dockerspec.LabelService: e.Service})
	if err != nil {
		return nil, c.engineFailure(err)
	}
	for _, s := range list {
		if !ours[s.ID] && s.Labels[dockerspec.OwnerRequest] != e.RequestID {
			return hold(s.ID, "carries the Compose labels of "+e.Service)
		}
	}
	return nil, nil
}

// syncsFile reports whether a watched path is a single file, whose target
// names the file rather than a directory.
func (c *Controller) syncsFile(s dockerspec.Sync) bool {
	info, err := os.Stat(filepath.Join(c.Workspace, filepath.FromSlash(s.Path)))
	return err == nil && !info.IsDir()
}

func (c *Controller) config(e *Execution) dockerengine.ContainerConfig {
	spec := e.Spec
	labels := map[string]string{}
	for k, v := range spec.Labels {
		labels[k] = v
	}
	labels[dockerspec.OwnerEngine] = c.EngineID
	labels[dockerspec.OwnerProject] = c.Project
	labels[dockerspec.OwnerService] = e.Service
	labels[dockerspec.OwnerRequest] = e.RequestID
	if profile := c.profileLabel(); profile != "" {
		labels[dockerspec.OwnerProfile] = profile
	}
	if e.Kind == dockerspec.KindJob {
		// Compose Watch and `docker compose down` leave one-off containers to
		// their owner.
		labels[dockerspec.LabelOneoff] = "True"
	}
	var env []string
	for k, v := range spec.Env {
		env = append(env, k+"="+v)
	}
	// A name alone takes the variable out of the image's.
	env = append(env, spec.UnsetEnv...)
	sort.Strings(env)
	config := dockerengine.ContainerConfig{
		Image: spec.Image.ID, Entrypoint: spec.Entrypoint, Cmd: spec.Cmd, WorkingDir: spec.WorkingDir, User: spec.User,
		Env: env, Labels: labels, AttachStdout: true, AttachStderr: true,
	}
	for _, v := range spec.Volumes {
		switch v.Type {
		case "volume":
			config.HostConfig.Mounts = append(config.HostConfig.Mounts, dockerengine.Mount{Type: "volume", Source: e.Volumes[v.Name], Target: v.Target, ReadOnly: v.ReadOnly})
		case "tmpfs":
			config.HostConfig.Mounts = append(config.HostConfig.Mounts, dockerengine.Mount{Type: "tmpfs", Target: v.Target, ReadOnly: v.ReadOnly})
		}
	}
	for _, s := range spec.Sync {
		// A volume cannot be mounted on a file, so a watched file is written
		// into the container itself.
		if c.syncsFile(s) {
			continue
		}
		// A fresh anonymous volume per container: it starts empty, receives
		// the current sources, and goes away with the container (`rm -v`).
		config.HostConfig.Mounts = append(config.HostConfig.Mounts, dockerengine.Mount{Type: "volume", Target: s.Target, VolumeOptions: &dockerengine.VolumeOptions{NoCopy: true}})
	}
	applyRuntime(&config, spec.Runtime, e.Kind)
	if h := spec.Ready; h != nil {
		config.Healthcheck = &dockerengine.Healthcheck{
			Test: h.Test, Interval: int64(duration(h.Interval, 0)), Timeout: int64(duration(h.Timeout, 0)),
			StartPeriod: int64(duration(h.StartPeriod, 0)), StartInterval: int64(duration(h.StartInterval, 0)), Retries: h.Retries,
		}
	}
	if len(spec.Networks) > 0 {
		config.HostConfig.NetworkMode = spec.Networks[0].Name
		config.Networking = &dockerengine.Networking{Endpoints: map[string]dockerengine.Endpoint{}}
		for _, n := range spec.Networks {
			endpoint := dockerengine.Endpoint{}
			if e.Kind == dockerspec.KindService {
				endpoint.Aliases = append([]string{e.Service}, n.Aliases...)
			}
			config.Networking.Endpoints[n.Name] = endpoint
		}
	}
	return config
}

// applyRuntime sets what the engine applies by itself. A job runs once.
func applyRuntime(config *dockerengine.ContainerConfig, r dockerspec.Runtime, kind dockerspec.Kind) {
	config.StopSignal, config.StopTimeout = r.StopSignal, r.StopSeconds
	host := &config.HostConfig
	host.Init, host.ReadonlyRootfs, host.Tmpfs = r.Init, r.ReadOnly, r.Tmpfs
	host.Memory, host.MemorySwap, host.MemoryReservation = r.Memory, r.MemorySwap, r.MemoryReservation
	host.NanoCPUs, host.PidsLimit, host.ShmSize = r.NanoCPUs, r.PidsLimit, r.ShmSize
	host.CapAdd, host.CapDrop, host.SecurityOpt, host.ExtraHosts = r.CapAdd, r.CapDrop, r.SecurityOpt, r.ExtraHosts
	if r.Restart != "" && kind == dockerspec.KindService {
		host.RestartPolicy = &dockerengine.RestartPolicy{Name: r.Restart, MaximumRetryCount: r.RestartRetries}
	}
	for _, u := range r.Ulimits {
		host.Ulimits = append(host.Ulimits, dockerengine.Ulimit(u))
	}
	if r.Logging != nil {
		host.LogConfig = &dockerengine.LogConfig{Type: r.Logging.Driver, Config: r.Logging.Options}
	}
}

// create pins the image and creates the container under the name derived
// from the request. A name already taken by this request's container means
// an earlier create was answered but the answer was lost.
func (c *Controller) create(ctx context.Context, e *Execution) (*Item, error) {
	if e.Spec.Image.ID == "" {
		image, err := c.Engine.InspectImage(ctx, e.Spec.Image.Ref)
		if dockerengine.IsNotFound(err) {
			reason := fmt.Sprintf("image %s for %s is not on the engine", e.Spec.Image.Ref, e.Service)
			next := []string{"docker", "compose", "-p", c.Project, "pull", e.Service}
			if e.Spec.Image.Build {
				next = []string{"docker", "compose", "-p", c.Project, "build", e.Service}
			}
			e.Phase, e.Reason = PhaseFailed, reason
			return &Item{Status: StatusFailed, Reason: reason, Next: next}, c.save(e, "")
		}
		if err != nil {
			return nil, c.engineFailure(err)
		}
		e.Spec.Image.ID, e.Spec.Image.Platform = image.ID, image.Platform()
	}
	config := c.config(e)
	binds, err := c.bindMounts(ctx, e.Spec)
	if err != nil {
		return nil, err
	}
	config.HostConfig.Mounts = append(config.HostConfig.Mounts, binds...)
	if e.Spec.NeedsInput() {
		if held, err := c.launch(ctx, e, &config); err != nil || held != nil {
			return held, err
		}
	}
	if err := c.save(e, "create"); err != nil {
		return nil, err
	}
	id, err := c.Engine.CreateContainer(ctx, e.Name, config)
	if err != nil {
		// The engine may have created it and lost the answer: look by name.
		ctr, inspectErr := c.Engine.InspectContainer(ctx, e.Name)
		switch {
		case inspectErr == nil && c.made(ctr, e):
			id = ctr.ID
		case inspectErr == nil:
			return &Item{Status: StatusHeld, Reason: fmt.Sprintf("container %s already uses the name %s", short(ctr.ID), e.Name), Next: []string{"docker", "container", "rm", "-f", "-v", ctr.ID}}, nil
		case ctx.Err() != nil:
			// Interrupted: the intent stays, and the same request observes
			// the name again.
			return nil, ctx.Err()
		case dockerengine.Unreachable(err) || dockerengine.Unreachable(inspectErr):
			return nil, c.engineFailure(err)
		default:
			reason, next := "the engine refused to create "+e.Service+": "+oneLine(err.Error()), c.guide("docker", "serve", "check")
			if len(binds) > 0 && strings.Contains(err.Error(), "bind source path does not exist") {
				// A missing path was to be created, so it is in the checkout
				// this process sees, unless it may not look there.
				if folder := c.unseen(e.Spec); folder != "" {
					e.Phase, e.Reason = PhaseFailed, folder+" does not exist, and Devtools may not look into the folder above it to create it; create it, then start again"
					return &Item{Status: StatusFailed, Reason: e.Reason, Next: c.again(e)}, c.save(e, "")
				}
				reason, next = "the project directory is no longer where "+ControlService+" was created with it; recreate that service from the project directory, then start again: "+oneLine(err.Error()), []string{"docker", "compose", "-p", c.Project, "up", "-d", "--wait", "--force-recreate", ControlService}
			}
			e.Phase, e.Reason = PhaseFailed, reason
			return &Item{Status: StatusFailed, Reason: reason, Next: next}, c.save(e, "")
		}
	}
	e.ContainerID, e.Phase = id, PhaseCreated
	return nil, c.save(e, "")
}

// fill checks what the created container mounts and copies the declared
// sources into its fresh source volumes.
func (c *Controller) fill(ctx context.Context, e *Execution) (*Item, error) {
	ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
	if dockerengine.IsNotFound(err) {
		return c.vanished(e)
	}
	if err != nil {
		return nil, c.engineFailure(err)
	}
	for _, v := range e.Spec.Volumes {
		name := e.Volumes[v.Name]
		if v.Type == "bind" {
			name = v.Folder()
		} else if v.Type != "volume" || v.Name == "" {
			continue
		}
		mounted := false
		for _, m := range ctr.Mounts {
			if m.Destination == path.Clean(v.Target) && m.Type == v.Type && (v.Type == "bind" || m.Name == name) {
				mounted = true
			}
		}
		if !mounted {
			return nil, fmt.Errorf("container %s does not mount %s at %s as recorded", short(e.ContainerID), name, v.Target)
		}
	}
	if len(e.Spec.Sync) == 0 || e.Filled {
		return nil, nil
	}
	hasRM := false
	for _, dir := range []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"} {
		ok, err := c.Engine.PathExists(ctx, e.ContainerID, dir+"/rm")
		if err != nil {
			return nil, c.engineFailure(err)
		}
		if ok {
			hasRM = true
			break
		}
	}
	if !hasRM {
		return c.discard(ctx, e, fmt.Sprintf("image %s has no rm, which Compose Watch needs to apply deleted files; add rm to the image or remove develop.watch", e.Spec.Image.Ref), nil)
	}
	uid, gid, owned, err := c.owner(ctx, e)
	if err != nil {
		return nil, err
	}
	for _, s := range e.Spec.Sync {
		source := filepath.Join(c.Workspace, filepath.FromSlash(s.Path))
		// Extracting a file from the root creates a missing parent directory,
		// as Compose Watch does.
		into, file := s.Target, ""
		if c.syncsFile(s) {
			into, file = "/", strings.TrimPrefix(path.Clean(s.Target), "/")
		}
		reader, writer := io.Pipe()
		read := make(chan error, 1)
		go func() {
			err := writeSource(writer, source, file, s, uid, gid)
			read <- err
			writer.CloseWithError(err)
		}()
		err := c.Engine.CopyTo(ctx, e.ContainerID, into, reader, owned)
		reader.CloseWithError(err)
		readErr := <-read
		if err != nil && errors.Is(readErr, io.ErrClosedPipe) {
			// The engine stopped reading, and err says why.
			readErr = nil
		}
		if readErr != nil {
			err = readErr
		}
		if err != nil {
			if readErr == nil && dockerengine.Unreachable(err) {
				return nil, c.engineFailure(err)
			}
			reason := fmt.Sprintf("copying %s to %s failed: %s", path.Join(".", s.Path), s.Target, oneLine(err.Error()))
			if errors.Is(readErr, fs.ErrPermission) {
				reason += "; if the service does not need that path, such as another service's data, add it to ignore in develop.watch"
			}
			return c.discard(ctx, e, reason, c.again(e))
		}
	}
	e.Filled = true
	return nil, c.save(e, e.Intent)
}

// discard removes a created container that cannot start, keeping the
// current service and its volumes.
func (c *Controller) discard(ctx context.Context, e *Execution, reason string, next []string) (*Item, error) {
	if err := c.save(e, "remove"); err != nil {
		return nil, err
	}
	if err := c.Engine.RemoveContainer(ctx, e.ContainerID); err != nil && !dockerengine.IsNotFound(err) {
		return nil, c.engineFailure(err)
	}
	ended := c.now()
	e.Phase, e.Reason, e.EndedAt, e.Removed = PhaseFailed, reason, &ended, true
	return &Item{Status: StatusFailed, Reason: reason, Next: next}, c.save(e, "")
}

func (c *Controller) vanished(e *Execution) (*Item, error) {
	reason := fmt.Sprintf("container %s was removed outside Devtools", short(e.ContainerID))
	ended := c.now()
	e.Phase, e.Reason, e.EndedAt = PhaseRemovedOutside, reason, &ended
	return &Item{Status: StatusFailed, Reason: reason, Next: c.again(e)}, c.save(e, "")
}

// start records the intent, starts, and settles a lost answer from the
// container's observed state.
func (c *Controller) start(ctx context.Context, state *ProjectState, e *Execution, r Request) (*Item, error) {
	var att *dockerengine.Attachment
	var in dockerlaunch.Input
	// resumed is a start an interruption cut off after the container, and
	// with values its command, had started.
	resumed := false
	if e.Input == nil && e.Intent == "start" {
		// Starting a one-shot service that already ran would run it twice.
		ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
		if err != nil && !dockerengine.IsNotFound(err) {
			return nil, c.engineFailure(err)
		}
		resumed = err == nil && !ctr.Started().IsZero()
	}
	if e.Input != nil {
		in = r.Inputs[e.Service]
		// What a started launcher did is settled first: a command that ran
		// with its values is kept whatever the request now carries.
		if ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID); err == nil && !ctr.Started().IsZero() {
			// The launcher starts the command only with its complete input;
			// one still waiting, or stopped, lost its stdin with the
			// connection that was to deliver it.
			waiting := false
			if ctr.Up() {
				if waiting, err = c.waiting(ctx, e.ContainerID); err != nil && !dockerengine.IsNotFound(err) {
					return nil, c.engineFailure(err)
				}
			}
			failed := false
			if !ctr.Up() && ctr.State.ExitCode == dockerlaunch.ExitCode {
				// The launcher reports a failure on stderr; its Ready line on
				// stdout shares the prefix.
				var stderr bytes.Buffer
				if err := c.Engine.Logs(ctx, e.ContainerID, 20, io.Discard, &stderr); err != nil && !dockerengine.IsNotFound(err) {
					return nil, c.engineFailure(err)
				}
				failed = launcherMessage(stderr.String()) != ""
			}
			if waiting || failed {
				return c.discard(ctx, e, "the values for "+e.Service+" were not delivered before an interruption", c.again(e))
			}
			// Any other state means the command ran with its values; a job
			// that already finished is collected, not run again.
			resumed = true
		}
		if !resumed {
			if _, ok := r.Inputs[e.Service]; !ok {
				return c.discard(ctx, e, e.Service+" receives profile values, and the request carries none", c.again(e))
			}
			if err := CheckInput(e.Service, in); err != nil {
				return c.discard(ctx, e, err.Error(), nil)
			}
			if held, err := c.verifyLauncher(ctx, e); err != nil || held != nil {
				return held, err
			}
			// The start event this start causes is not a restart to deliver to.
			// One its restart policy makes meanwhile is, and is delivered to
			// once this delivery is recorded.
			c.Inputs.claim(e.ContainerID)
			defer func() {
				if c.Inputs.release(e.ContainerID) {
					c.redeliver(ctx, e.ContainerID, func(string) {})
				}
			}()
			var err error
			if att, err = c.Engine.Attach(ctx, e.ContainerID); err != nil {
				if dockerengine.IsNotFound(err) {
					return c.vanished(e)
				}
				return nil, c.engineFailure(err)
			}
			defer att.Close()
		}
	}
	var startErr error
	if !resumed {
		if err := c.save(e, "start"); err != nil {
			return nil, err
		}
		startErr = c.Engine.StartContainer(ctx, e.ContainerID)
	}
	ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
	if dockerengine.IsNotFound(err) {
		return c.vanished(e)
	}
	if err != nil {
		return nil, c.engineFailure(err)
	}
	if ctr.Started().IsZero() {
		if startErr == nil {
			startErr = fmt.Errorf("the engine did not start it")
		}
		if dockerengine.Unreachable(startErr) {
			return nil, c.engineFailure(startErr)
		}
		return c.discard(ctx, e, "the engine could not start "+e.Service+": "+oneLine(startErr.Error()), c.guide("docker", "serve", "check"))
	}
	started := ctr.Started()
	if att != nil {
		if err := deliver(ctx, att, in); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return c.discard(ctx, e, "the launcher of "+e.Service+" did not start it: "+oneLine(err.Error()), nil)
		}
		delivered := c.now()
		e.Input.Version, e.Input.Select, e.Input.DeliveredAt, e.Input.Secret, e.Input.Sources, e.Input.Proxies = in.Version, in.Select, &delivered, len(in.Patterns) > 0, in.Sources, in.Proxies
		c.Inputs.put(e.ContainerID, in, started)
	}
	if resumed && e.Input != nil {
		delivered := c.now()
		e.Input.DeliveredAt = &delivered
		// Only the values it received mask its output.
		if in.Version != "" && in.Version == e.Input.Version {
			c.Inputs.put(e.ContainerID, in, started)
		}
	}
	e.Phase, e.StartedAt = PhaseRunning, &started
	if e.Kind == dockerspec.KindService {
		state.Services[e.Service] = e.ID
		if err := c.Store.SaveProject(*state); err != nil {
			return nil, err
		}
	}
	return nil, c.save(e, "")
}

func (c *Controller) stopTimeout(e *Execution) time.Duration {
	if seconds := e.Spec.Runtime.StopSeconds; seconds != nil {
		return time.Duration(*seconds) * time.Second
	}
	if c.StopTimeout == 0 {
		return 10 * time.Second
	}
	return c.StopTimeout
}

// stop stops a recorded container and keeps it until its replacement is
// ready.
func (c *Controller) stop(ctx context.Context, e *Execution, phase string) error {
	if e.ContainerID == "" || e.Phase == PhaseRemovedOutside || e.Removed {
		return nil
	}
	if e.EndedAt != nil {
		// The engine starts a stopped container with restart: always again
		// when it restarts itself, and anyone can with `docker start`.
		ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
		if err != nil && !dockerengine.IsNotFound(err) {
			return c.engineFailure(err)
		}
		if err != nil || !ctr.State.Running {
			return nil
		}
	}
	if err := c.save(e, "stop"); err != nil {
		return err
	}
	err := c.Engine.StopContainer(ctx, e.ContainerID, c.stopTimeout(e))
	if dockerengine.IsNotFound(err) {
		_, err := c.vanished(e)
		return err
	}
	if err != nil {
		// Not recorded as stopped while it may still run.
		return c.engineFailure(err)
	}
	ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
	if err != nil && !dockerengine.IsNotFound(err) {
		return c.engineFailure(err)
	}
	ended := c.now()
	e.Phase, e.EndedAt = phase, &ended
	if err == nil {
		code := ctr.State.ExitCode
		e.ExitCode = &code
	}
	return c.save(e, "")
}

// remove deletes a stopped container and its anonymous volumes; named
// volumes stay.
func (c *Controller) remove(ctx context.Context, e *Execution) error {
	if err := c.save(e, "remove"); err != nil {
		return err
	}
	if err := c.Engine.RemoveContainer(ctx, e.ContainerID); err != nil && !dockerengine.IsNotFound(err) {
		return c.engineFailure(err)
	}
	c.Inputs.forget(e.ContainerID)
	e.Removed = true
	return c.save(e, "")
}

// logLimit bounds each stream of the job output kept in its record.
const logLimit = 1 << 20

// capped keeps the end of a stream, where a failure is explained.
type capped struct {
	buf       []byte
	truncated bool
}

func (w *capped) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if len(w.buf) > 2*logLimit {
		w.trim()
	}
	return len(p), nil
}

func (w *capped) trim() {
	if len(w.buf) > logLimit {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-logLimit:]...)
		w.truncated = true
	}
}

// text returns what was kept, from the first whole line when the start was
// dropped.
func (w *capped) text() string {
	w.trim()
	if w.truncated {
		if _, rest, ok := bytes.Cut(w.buf, []byte("\n")); ok && len(rest) > 0 {
			return string(rest)
		}
	}
	return string(w.buf)
}

// job runs a one-off container to its exit, records the exit code and
// output, then removes the container and its anonymous volumes.
func (c *Controller) job(ctx context.Context, state *ProjectState, e *Execution, r Request) (Item, error) {
	if done, err := c.ended(ctx, e); err != nil {
		return Item{}, err
	} else if done {
		return c.jobItem(e), nil
	}
	if e.ContainerID == "" {
		if held, err := c.networks(ctx, e); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return Item{}, err
		}
		if held, err := c.volumes(ctx, state, e, r); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return Item{}, err
		}
		if held, err := c.create(ctx, e); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return Item{}, err
		}
	}
	if e.Phase == PhaseCreated {
		if held, err := c.fill(ctx, e); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return Item{}, err
		}
		if held, err := c.start(ctx, state, e, r); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return Item{}, err
		}
	}
	if err := c.await(ctx, state, e); err != nil {
		return Item{}, err
	}
	// `project down` or another request may have settled it meanwhile.
	if done, err := c.ended(ctx, e); err != nil {
		return Item{}, err
	} else if done {
		return c.jobItem(e), nil
	}
	return c.collect(ctx, e, r)
}

// ended reports a job whose outcome is recorded; a remove interrupted after
// that finishes now.
func (c *Controller) ended(ctx context.Context, e *Execution) (bool, error) {
	if e.Phase == PhaseExited && e.ContainerID != "" && !e.Removed {
		return true, c.remove(ctx, e)
	}
	return e.Phase == PhaseExited || e.Phase == PhaseFailed || e.Phase == PhaseRemovedOutside, nil
}

// await waits for a job to exit without holding the records, so other
// requests go on while it runs, and reads what they changed.
func (c *Controller) await(ctx context.Context, state *ProjectState, e *Execution) error {
	c.mu().Unlock()
	_, waitErr := c.Engine.WaitContainer(ctx, e.ContainerID)
	c.mu().Lock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := c.resolve(true); err != nil {
		return err
	}
	current, err := c.Store.Project(c.Project, c.EngineID)
	if err != nil {
		return err
	}
	*state = current
	latest, found, err := c.Store.Execution(e.ID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("execution %s is missing from the controller state", e.ID)
	}
	*e = latest
	if waitErr != nil && !dockerengine.IsNotFound(waitErr) {
		return c.engineFailure(waitErr)
	}
	return nil
}

// settleJobs records the outcome of jobs a stopped control service left
// behind. One that still runs goes on, and `project down` can stop it. One
// whose output needs values this service does not hold waits for its own
// request, which carries them, or for `project down`.
func (c *Controller) settleJobs(ctx context.Context, state *ProjectState, request string) error {
	executions, err := c.Store.Executions()
	if err != nil {
		return err
	}
	for i := range executions {
		e := &executions[i]
		if e.Kind != dockerspec.KindJob || e.RequestID == request || !unfinished(*e) {
			continue
		}
		err := c.settleJob(ctx, state, e)
		var refused *dockerengine.Error
		if errors.As(err, &refused) {
			// The engine refuses something about this job only: status still
			// lists it, and this request has nothing to do with it.
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// settleJob finishes the record of a job from what its container shows.
func (c *Controller) settleJob(ctx context.Context, state *ProjectState, e *Execution) error {
	if done, err := c.ended(ctx, e); err != nil || done {
		return err
	}
	if found, err := c.observeCreate(ctx, e); err != nil || !found {
		return err
	}
	ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
	if dockerengine.IsNotFound(err) {
		_, err := c.vanished(e)
		return err
	}
	if err != nil {
		return c.engineFailure(err)
	}
	if e.Phase == PhaseCreated {
		if ctr.Started().IsZero() {
			_, err := c.discard(ctx, e, "interrupted before it started", nil)
			return err
		}
		e.Intent = "start"
		if held, err := c.start(ctx, state, e, Request{Op: "run"}); err != nil || held != nil {
			return err
		}
	}
	if ctr.State.Running {
		return nil
	}
	if _, held := c.Inputs.get(e.ContainerID); !held && e.Input != nil && e.Input.Secret {
		return nil
	}
	_, err = c.collect(ctx, e, Request{Op: "run"})
	return err
}

// collect records the exit code and output of a job that exited, then
// removes its container and anonymous volumes.
func (c *Controller) collect(ctx context.Context, e *Execution, r Request) (Item, error) {
	code, err := c.Engine.WaitContainer(ctx, e.ContainerID)
	if dockerengine.IsNotFound(err) {
		held, err := c.vanished(e)
		return *held, err
	}
	if err != nil {
		return Item{}, c.engineFailure(err)
	}
	var stdout, stderr capped
	// The recorded output never holds a secret value of the job's input.
	var patterns [][]byte
	if e.Input != nil {
		in, ok := c.Inputs.get(e.ContainerID)
		if given := r.Inputs[e.Service]; !ok && given.Version != "" && given.Version == e.Input.Version {
			in, ok = given, true
		}
		if !ok && e.Input.Secret {
			// The values the job received changed before its output was
			// read: it cannot be masked, so it is not kept.
			ended := c.now()
			e.Phase, e.ExitCode, e.EndedAt = PhaseExited, &code, &ended
			e.Reason = "its output was not kept: the values it received changed before Devtools could mask it"
			e.Logs = &JobLogs{}
			if err := c.save(e, ""); err != nil {
				return Item{}, err
			}
			if err := c.remove(ctx, e); err != nil {
				return Item{}, err
			}
			return c.jobItem(e), nil
		}
		patterns = in.Patterns
	}
	if err := c.logs(ctx, e, 0, patterns, &stdout, &stderr); err != nil && !dockerengine.IsNotFound(err) {
		var refused *dockerengine.Error
		if !errors.As(err, &refused) {
			return Item{}, c.engineFailure(err)
		}
		// Such as a log driver that cannot be read: the job ended all the
		// same, and its exit code is known.
		e.Reason = "its output could not be read: " + oneLine(refused.Message)
	}
	ended := c.now()
	e.Phase, e.ExitCode, e.EndedAt = PhaseExited, &code, &ended
	e.Logs = &JobLogs{Stdout: stdout.text(), Stderr: stderr.text()}
	e.Logs.Truncated = stdout.truncated || stderr.truncated
	if err := c.save(e, ""); err != nil {
		return Item{}, err
	}
	if err := c.remove(ctx, e); err != nil {
		return Item{}, err
	}
	return c.jobItem(e), nil
}

func (c *Controller) jobItem(e *Execution) Item {
	item := Item{Status: StatusExited, Changed: true, ContainerID: e.ContainerID, ExitCode: e.ExitCode, Logs: e.Logs, Reason: e.Reason}
	if e.Phase != PhaseExited {
		item.Status = StatusFailed
	}
	return item
}

// current returns the current execution of the service a command runs: the
// one the command started, or else the one it targets now.
func (c *Controller) current(state ProjectState, command string) (*Execution, error) {
	var target *Execution
	for _, id := range state.Services {
		e, found, err := c.Store.Execution(id)
		if err != nil {
			return nil, err
		}
		if !found || !c.runs(command, e) {
			continue
		}
		if e.Command == command {
			return &e, nil
		}
		target = &e
	}
	return target, nil
}

// down stops and removes every container of each command: its service's
// current one, one an interrupted start left, and a running job. Without
// commands it does so for everything recorded. Named volumes stay for the
// next start. save keeps each outcome before the next command.
func (c *Controller) down(ctx context.Context, state *ProjectState, r Request, items *[]Item, save func() error) error {
	executions, err := c.Store.Executions()
	if err != nil {
		return err
	}
	live := slices.DeleteFunc(executions, func(e Execution) bool {
		return state.Services[e.Service] != e.ID && !unfinished(e)
	})
	commands := r.Commands
	if len(commands) == 0 {
		names := map[string]bool{}
		for _, e := range live {
			names[e.Command] = true
		}
		commands = slices.Sorted(maps.Keys(names))
	}
	for _, command := range commands {
		item := Item{Command: command, Status: StatusAbsent}
		for i := range live {
			e := &live[i]
			if !c.runs(command, *e) {
				continue
			}
			current := state.Services[e.Service] == e.ID
			if !current && !unfinished(*e) {
				continue // an earlier name of this request covered it
			}
			if found, err := c.observeCreate(ctx, e); err != nil {
				return err
			} else if !found && !current {
				continue
			}
			if e.Kind == dockerspec.KindJob {
				err = c.stopJob(ctx, e)
			} else {
				err = c.stop(ctx, e, PhaseStopped)
			}
			if err != nil {
				return err
			}
			gone := e.Phase == PhaseRemovedOutside
			if !gone && !e.Removed && e.ContainerID != "" {
				if err := c.remove(ctx, e); err != nil {
					return err
				}
			}
			// The current container names the item; others it left behind
			// only mark it changed.
			if item.ExecutionID == "" || current {
				item.Service, item.ExecutionID, item.ContainerID = e.Service, e.ID, e.ContainerID
			}
			if !gone {
				item.Reason = ""
			} else if !item.Changed {
				// Nothing was left to stop, and its record is cleared.
				item.Reason = e.Reason
			}
			item.Status, item.Changed = StatusStopped, true
		}
		// A resumed request keeps what it reported before the interruption.
		if i := slices.IndexFunc(*items, func(done Item) bool { return done.Command == command }); i < 0 {
			*items = append(*items, item)
		} else if item.Changed {
			(*items)[i] = item
		}
		if err := save(); err != nil {
			return err
		}
		changed := false
		for _, e := range live {
			if c.runs(command, e) && state.Services[e.Service] == e.ID {
				delete(state.Services, e.Service)
				changed = true
			}
		}
		if changed {
			if err := c.Store.SaveProject(*state); err != nil {
				return err
			}
		}
	}
	return nil
}

// stopJob stops a job that still runs and records its outcome, which the
// request that started it then reports.
func (c *Controller) stopJob(ctx context.Context, e *Execution) error {
	ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
	if dockerengine.IsNotFound(err) {
		_, err := c.vanished(e)
		return err
	}
	if err != nil {
		return c.engineFailure(err)
	}
	if ctr.Started().IsZero() {
		_, err := c.discard(ctx, e, "stopped before it started", nil)
		return err
	}
	if ctr.State.Running {
		e.Reason = "stopped by `project down`"
		if err := c.save(e, "stop"); err != nil {
			return err
		}
		if err := c.Engine.StopContainer(ctx, e.ContainerID, c.stopTimeout(e)); err != nil && !dockerengine.IsNotFound(err) {
			return c.engineFailure(err)
		}
	}
	_, err = c.collect(ctx, e, Request{Op: "run"})
	return err
}
