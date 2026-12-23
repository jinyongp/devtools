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
	"os"
	"path"
	"path/filepath"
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
	CopyTo(ctx context.Context, id, path string, archive io.Reader) error
	PathExists(ctx context.Context, id, path string) (bool, error)
	Logs(ctx context.Context, id string, tail int, stdout, stderr io.Writer) error
	CreateVolume(ctx context.Context, name string, labels map[string]string) (dockerengine.Volume, error)
	InspectVolume(ctx context.Context, name string) (dockerengine.Volume, error)
	ListVolumes(ctx context.Context, labels map[string]string) ([]dockerengine.Volume, error)
	RemoveVolume(ctx context.Context, name string) error
	InspectNetwork(ctx context.Context, name string) (dockerengine.Network, error)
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
	if len(r.Commands) == 0 || r.Op == "run" && len(r.Commands) != 1 {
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
	if r.Op == "down" {
		result.Items, err = c.down(ctx, &state, r)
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
				if e, found, err := c.Store.Execution(current); err != nil {
					return err
				} else if found && c.alive(ctx, e) {
					return nil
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
		if input.Specs[service].NeedsInput() {
			in, ok := r.Inputs[service]
			if !ok {
				return Receipt{}, &Failure{Code: "input_missing", Message: service + " receives profile values, and the request carries none; send it from the devtools service", Next: c.guide("project", r.Op, input.Commands[service])}
			}
			if err := CheckInput(service, in); err != nil {
				return Receipt{}, &Failure{Code: "input_too_large", Message: err.Error()}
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
	e.Spec, e.Volumes, e.Input = spec, nil, inputRecord(spec, r)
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
func (c *Controller) alive(ctx context.Context, e Execution) bool {
	if e.ContainerID == "" {
		return false
	}
	ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
	return err == nil && ctr.State.Running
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
		running := ctr.State.Running && !ctr.State.Restarting
		switch condition {
		case "service_completed_successfully":
			if !ctr.State.Running && ctr.State.Status == "exited" {
				if ctr.State.ExitCode == 0 {
					return nil
				}
				return fmt.Errorf("exited with code %d", ctr.State.ExitCode)
			}
		case "service_healthy":
			if !running && ctr.State.Status != "created" {
				return fmt.Errorf("exited with code %d", ctr.State.ExitCode)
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
				return fmt.Errorf("exited with code %d", ctr.State.ExitCode)
			}
		}
		if time.Now().After(deadline) {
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
	if h := spec.Ready; h != nil {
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
		return Item{Status: StatusFailed, ContainerID: e.ContainerID, Reason: e.Reason, Next: c.guide("project", "up", e.Command)}, nil
	}
	if e.Removed && state.Services[e.Service] != e.ID {
		// A later request removed this one's container when it replaced or
		// stopped the service; it no longer runs this request.
		return Item{Status: StatusFailed, ContainerID: e.ContainerID, Reason: "a later request replaced or stopped " + e.Service + ", and Devtools removed this request's container " + short(e.ContainerID), Next: c.guide("project", "up", e.Command)}, nil
	}
	if e.ContainerID == "" {
		if err := c.sweep(ctx, state, e, previous); err != nil {
			return item, err
		}
		// Overlap comes first, so a held start leaves no empty volume behind.
		if held, err := c.overlap(ctx, state, e, previous); err != nil || held != nil {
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
		if previous != nil {
			if err := c.stop(ctx, state, previous, PhaseStopped); err != nil {
				return item, err
			}
		}
		if held, err := c.start(ctx, state, e, r); err != nil || held != nil {
			if held != nil {
				return *held, err
			}
			return item, err
		}
	}
	// The new container runs now, ready or not; the stopped one it replaced
	// goes, so no container of this service is left behind.
	if previous != nil && previous.ContainerID != "" && !previous.Removed && previous.Phase != PhaseRemovedOutside {
		if err := c.stop(ctx, state, previous, PhaseStopped); err != nil {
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
	if e.Spec.Ready != nil {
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

// sweep stops and removes service containers of this service that earlier
// requests recorded but did not finish removing, such as one replaced by a
// start that was interrupted, so they neither linger nor hold the service.
// The current service stays until this execution replaces it.
func (c *Controller) sweep(ctx context.Context, state *ProjectState, e *Execution, previous *Execution) error {
	executions, err := c.Store.Executions()
	if err != nil {
		return err
	}
	for i := range executions {
		old := &executions[i]
		if old.Service != e.Service || old.Kind != dockerspec.KindService || old.ID == e.ID || old.ID == state.Services[e.Service] || previous != nil && old.ID == previous.ID {
			continue
		}
		if old.ContainerID == "" || old.Removed || old.Phase == PhaseRemovedOutside {
			continue
		}
		if err := c.stop(ctx, nil, old, PhaseStopped); err != nil {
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
		if v.Type != "volume" || e.Volumes[v.Name] != "" {
			continue
		}
		if rec, ok := state.Volumes[v.Name]; ok {
			volume, err := c.Engine.InspectVolume(ctx, rec.Name)
			switch {
			case err == nil && volume.Labels[dockerspec.OwnerRequest] == rec.RequestID:
				e.Volumes[v.Name] = rec.Name
				continue
			case err != nil && !dockerengine.IsNotFound(err):
				return nil, c.engineFailure(err)
			case rec.RequestID == e.RequestID:
				// This request recorded it and its create was not answered:
				// create it again under the same name below.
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
		state.Volumes[v.Name] = VolumeRecord{Key: v.Name, Name: name, RequestID: e.RequestID, CreatedAt: c.now()}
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
		e.Volumes[v.Name] = name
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

func (c *Controller) aliases(spec dockerspec.Spec) []string {
	out := []string{spec.Service}
	for _, n := range spec.Networks {
		for _, a := range n.Aliases {
			if !contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// overlap holds a service when a container Devtools has no record of uses
// its name on one of its networks or carries its Compose service labels:
// Docker DNS would split requests between the two.
func (c *Controller) overlap(ctx context.Context, state *ProjectState, e *Execution, previous *Execution) (*Item, error) {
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
	names := c.aliases(e.Spec)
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
		if dockerengine.IsNotFound(err) {
			reason := fmt.Sprintf("Compose network %s does not exist; Compose creates it when a service on it starts", n.Name)
			return &Item{Status: StatusHeld, Reason: reason, Next: []string{"docker", "compose", "-p", c.Project, "up", "-d", "--wait"}}, nil
		}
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
			for _, endpoint := range ctr.NetworkSettings.Networks {
				for _, alias := range endpoint.Aliases {
					if contains(names, alias) {
						return hold(ctr.ID, fmt.Sprintf("answers to %s on network %s", alias, n.Name))
					}
				}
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
		case inspectErr == nil && ctr.Config.Labels[dockerspec.OwnerRequest] == e.RequestID && ctr.Config.Labels[dockerspec.OwnerService] == e.Service && c.ownLabel(ctr.Config.Labels[dockerspec.OwnerProfile]):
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
			reason := "the engine refused to create " + e.Service + ": " + oneLine(err.Error())
			e.Phase, e.Reason = PhaseFailed, reason
			return &Item{Status: StatusFailed, Reason: reason, Next: c.guide("docker", "serve", "check")}, c.save(e, "")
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
		if v.Type != "volume" {
			continue
		}
		mounted := false
		for _, m := range ctr.Mounts {
			if m.Destination == v.Target && m.Name == e.Volumes[v.Name] {
				mounted = true
			}
		}
		if !mounted {
			return nil, fmt.Errorf("container %s does not mount %s at %s as recorded", short(e.ContainerID), e.Volumes[v.Name], v.Target)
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
			err := writeSource(writer, source, file, s.Ignore)
			read <- err
			writer.CloseWithError(err)
		}()
		err := c.Engine.CopyTo(ctx, e.ContainerID, into, reader)
		reader.CloseWithError(err)
		readErr := <-read
		if readErr != nil {
			err = readErr
		}
		if err != nil {
			if readErr == nil && dockerengine.Unreachable(err) {
				return nil, c.engineFailure(err)
			}
			return c.discard(ctx, e, fmt.Sprintf("copying %s to %s failed: %s", path.Join(".", s.Path), s.Target, oneLine(err.Error())), c.guide("project", "up", e.Command))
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
	return &Item{Status: StatusFailed, Reason: reason, Next: c.guide("project", "up", e.Command)}, c.save(e, "")
}

// start records the intent, starts, and settles a lost answer from the
// container's observed state.
func (c *Controller) start(ctx context.Context, state *ProjectState, e *Execution, r Request) (*Item, error) {
	var att *dockerengine.Attachment
	var in dockerlaunch.Input
	// resumed is a start an interruption cut off after the launcher took its
	// input and started the command.
	resumed := false
	if e.Input != nil {
		in = r.Inputs[e.Service]
		// What a started launcher did is settled first: a command that ran
		// with its values is kept whatever the request now carries.
		if ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID); err == nil && !ctr.Started().IsZero() {
			// The launcher starts the command only with its complete input;
			// one still waiting, or stopped, lost its stdin with the
			// connection that was to deliver it.
			waiting := false
			if ctr.State.Running {
				if waiting, err = c.waiting(ctx, e.ContainerID); err != nil && !dockerengine.IsNotFound(err) {
					return nil, c.engineFailure(err)
				}
			}
			failed := false
			if !ctr.State.Running && ctr.State.ExitCode == dockerlaunch.ExitCode {
				// The launcher reports a failure on stderr; its Ready line on
				// stdout shares the prefix.
				var stderr bytes.Buffer
				if err := c.Engine.Logs(ctx, e.ContainerID, 20, io.Discard, &stderr); err != nil && !dockerengine.IsNotFound(err) {
					return nil, c.engineFailure(err)
				}
				failed = launcherMessage(stderr.String()) != ""
			}
			if waiting || failed {
				return c.discard(ctx, e, "the values for "+e.Service+" were not delivered before an interruption", c.guide("project", r.Op, e.Command))
			}
			// Any other state means the command ran with its values; a job
			// that already finished is collected, not run again.
			resumed = true
		}
		if !resumed {
			if _, ok := r.Inputs[e.Service]; !ok {
				return c.discard(ctx, e, e.Service+" receives profile values, and the request carries none", c.guide("project", r.Op, e.Command))
			}
			if err := CheckInput(e.Service, in); err != nil {
				return c.discard(ctx, e, err.Error(), nil)
			}
			if held, err := c.verifyLauncher(ctx, e); err != nil || held != nil {
				return held, err
			}
			// The start event this start causes is not a restart to deliver to.
			c.Inputs.claim(e.ContainerID)
			defer c.Inputs.release(e.ContainerID)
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
	if resumed {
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

// stop stops a recorded container and keeps it until its replacement is
// ready.
func (c *Controller) stop(ctx context.Context, state *ProjectState, e *Execution, phase string) error {
	if e.ContainerID == "" || e.Phase == PhaseRemovedOutside || e.EndedAt != nil {
		return nil
	}
	if err := c.save(e, "stop"); err != nil {
		return err
	}
	timeout := c.StopTimeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	err := c.Engine.StopContainer(ctx, e.ContainerID, timeout)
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

// logLimit bounds the job output kept in its record.
const logLimit = 1 << 20

type capped struct {
	buf       bytes.Buffer
	truncated bool
}

func (w *capped) Write(p []byte) (int, error) {
	if room := logLimit - w.buf.Len(); room < len(p) {
		w.truncated = true
		if room > 0 {
			w.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return w.buf.Write(p)
}

// job runs a one-off container to its exit, records the exit code and
// output, then removes the container and its anonymous volumes.
func (c *Controller) job(ctx context.Context, state *ProjectState, e *Execution, r Request) (Item, error) {
	if e.Phase == PhaseExited || e.Phase == PhaseFailed || e.Phase == PhaseRemovedOutside {
		// A remove interrupted after the exit was recorded finishes now.
		if e.Phase == PhaseExited && e.ContainerID != "" && !e.Removed {
			if err := c.remove(ctx, e); err != nil {
				return Item{}, err
			}
		}
		return c.jobItem(e), nil
	}
	if e.ContainerID == "" {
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
	var outW, errW io.Writer = &stdout, &stderr
	var closers []io.Closer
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
		mo, err := masked(&stdout, in.Patterns)
		if err != nil {
			return Item{}, err
		}
		me, err := masked(&stderr, in.Patterns)
		if err != nil {
			_ = mo.Close()
			return Item{}, err
		}
		filtered := withoutReady(mo)
		outW, errW, closers = filtered, me, []io.Closer{filtered, mo, me}
	}
	logsErr := c.Engine.Logs(ctx, e.ContainerID, 0, outW, errW)
	for _, closer := range closers {
		_ = closer.Close()
	}
	if err := logsErr; err != nil && !dockerengine.IsNotFound(err) {
		return Item{}, c.engineFailure(err)
	}
	ended := c.now()
	e.Phase, e.ExitCode, e.EndedAt = PhaseExited, &code, &ended
	e.Logs = &JobLogs{Stdout: stdout.buf.String(), Stderr: stderr.buf.String(), Truncated: stdout.truncated || stderr.truncated}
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

// down stops and removes the current container of each command's service.
// Named volumes stay for the next start.
func (c *Controller) down(ctx context.Context, state *ProjectState, r Request) ([]Item, error) {
	var items []Item
	for _, command := range r.Commands {
		service := ""
		var current *Execution
		for svc, id := range state.Services {
			e, found, err := c.Store.Execution(id)
			if err != nil {
				return nil, err
			}
			if found && e.Command == command {
				service, current = svc, &e
			}
		}
		if current == nil {
			items = append(items, Item{Command: command, Status: StatusAbsent})
			continue
		}
		item := Item{Command: command, Service: service, ExecutionID: current.ID, ContainerID: current.ContainerID}
		if err := c.stop(ctx, state, current, PhaseStopped); err != nil {
			return nil, err
		}
		if current.Phase == PhaseRemovedOutside {
			item.Status, item.Reason = StatusAbsent, current.Reason
		} else {
			if err := c.remove(ctx, current); err != nil {
				return nil, err
			}
			item.Status, item.Changed = StatusStopped, true
		}
		delete(state.Services, service)
		if err := c.Store.SaveProject(*state); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}
