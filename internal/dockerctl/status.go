package dockerctl

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerlaunch"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

// ServiceStatus is one recorded service as the engine shows it now.
type ServiceStatus struct {
	Command string `json:"command"`
	Service string `json:"service"`
	// Kind is "job" for a one-off run and empty for a service.
	Kind        string     `json:"kind,omitempty"`
	ExecutionID string     `json:"execution_id"`
	ContainerID string     `json:"container_id,omitempty"`
	RequestID   string     `json:"request_id"`
	State       string     `json:"state"`
	Health      string     `json:"health,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	Restarts    int        `json:"restarts,omitempty"`
	ExitCode    *int       `json:"exit_code,omitempty"`
	Image       string     `json:"image"`
	Volumes     []string   `json:"volumes,omitempty"`
	// Values names the env and bundle the service's values were read with.
	Values *dockerlaunch.Selection `json:"values,omitempty"`
	// Delivered are the public proxy addresses the service received.
	Delivered map[string]string `json:"delivered,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	Next      []string          `json:"next,omitempty"`
}

// Unrecorded is a container or volume that carries this project's labels
// but that Devtools has no record of creating. It is shown, never adopted or
// removed automatically.
type Unrecorded struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Service string `json:"service,omitempty"`
	// Profile names another Devtools profile whose records name it.
	Profile string   `json:"profile,omitempty"`
	Reason  string   `json:"reason"`
	Next    []string `json:"next"`
}

// Status is the recorded services and the unrecorded resources of the
// project.
type Status struct {
	Project    string          `json:"project"`
	Services   []ServiceStatus `json:"services"`
	Unrecorded []Unrecorded    `json:"unrecorded"`
}

// Status observes every recorded service by its stored container ID. A
// container the engine no longer has is reported as removed outside
// Devtools, and a later start than the recorded one as an external restart.
// managed names services the project manages now, so containers Compose
// created for them are listed as unrecorded too.
func (c *Controller) Status(ctx context.Context, managed []string) (Status, error) {
	status := Status{Project: c.Project, Services: []ServiceStatus{}, Unrecorded: []Unrecorded{}}
	// Observation records what it sees only while no request is changing
	// the same records.
	persist := c.mu().TryLock()
	if persist {
		defer c.mu().Unlock()
	}
	if err := c.resolve(persist); err != nil {
		return status, err
	}
	state, err := c.Store.Project(c.Project, c.EngineID)
	if err != nil {
		return status, err
	}
	services := make([]string, 0, len(state.Services))
	for service := range state.Services {
		services = append(services, service)
	}
	sort.Strings(services)
	for _, service := range services {
		e, found, err := c.Store.Execution(state.Services[service])
		if err != nil {
			return status, err
		}
		if !found {
			continue
		}
		s, changed, err := c.observe(ctx, &e)
		if err != nil {
			return status, err
		}
		if changed && persist {
			if err := c.Store.SaveExecution(e); err != nil {
				return status, err
			}
		}
		if rec, ok := state.DBAuth[service]; ok && rec.Current != rec.Initialized && s.Reason == "" && rec.Volume == e.Volumes[rec.Auth.Volume] {
			s.Reason, s.Next = c.dbAuthNotice(e, rec)
		}
		status.Services = append(status.Services, s)
	}
	left, err := c.left(ctx, state, persist)
	if err != nil {
		return status, err
	}
	status.Services = append(status.Services, left...)
	status.Unrecorded, err = c.unrecorded(ctx, state, managed)
	return status, err
}

// left lists the recorded containers that are no service's current one:
// jobs, and a service container that an interrupted start left running.
// idle says no request is changing the records, so nothing carries them on.
func (c *Controller) left(ctx context.Context, state ProjectState, idle bool) ([]ServiceStatus, error) {
	executions, err := c.Store.Executions()
	if err != nil {
		return nil, err
	}
	var out []ServiceStatus
	for i := range executions {
		e := &executions[i]
		if e.ContainerID == "" || !unfinished(*e) || state.Services[e.Service] == e.ID {
			continue
		}
		s, _, err := c.observe(ctx, e)
		if err != nil {
			return nil, err
		}
		job := e.Kind == dockerspec.KindJob
		switch {
		case s.State == PhaseRemovedOutside || s.State == "created" || !job && s.State != "running":
			continue
		case job:
			s.Kind = string(e.Kind)
			if s.State != "running" && idle {
				s.Reason, s.Next = "ended while the control service was not running, and its container is still there", c.guide("project", "down", e.Command)
			}
		case idle:
			var args []string
			if e.Input != nil {
				args = e.Input.Select.Args
			}
			s.Reason, s.Next = "was started by a request that did not finish", c.again(e, args...)
		}
		out = append(out, s)
	}
	return out, nil
}

func (c *Controller) observe(ctx context.Context, e *Execution) (ServiceStatus, bool, error) {
	s := ServiceStatus{Command: e.Command, Service: e.Service, ExecutionID: e.ID, ContainerID: e.ContainerID, RequestID: e.RequestID, Image: e.Spec.Image.ID, Reason: e.Reason, Restarts: e.Restarts, StartedAt: e.StartedAt, ExitCode: e.ExitCode}
	if e.Input != nil {
		selected := e.Input.Select
		s.Values, s.Delivered = &selected, e.Input.Proxies
	}
	if s.Reason == "dependency" {
		s.Reason = ""
	}
	for _, name := range e.Volumes {
		s.Volumes = append(s.Volumes, name)
	}
	sort.Strings(s.Volumes)
	if e.ContainerID == "" {
		s.State = e.Phase
		return s, false, nil
	}
	ctr, err := c.Engine.InspectContainer(ctx, e.ContainerID)
	if dockerengine.IsNotFound(err) {
		changed := e.Phase != PhaseRemovedOutside
		if changed {
			ended := c.now()
			e.Phase, e.EndedAt = PhaseRemovedOutside, &ended
			e.Reason = fmt.Sprintf("container %s was removed outside Devtools", short(e.ContainerID))
		}
		s.State, s.Reason, s.Next = PhaseRemovedOutside, e.Reason, c.again(e)
		return s, changed, nil
	}
	if err != nil {
		return s, false, c.engineFailure(err)
	}
	changed := false
	s.State, s.Health = ctr.State.Status, ctr.Health()
	if started := ctr.Started(); !started.IsZero() && e.StartedAt != nil && started.Sub(*e.StartedAt) > time.Millisecond {
		// Started again without Devtools, such as a Compose Watch
		// sync+restart or `docker restart`.
		e.Restarts++
		e.StartedAt = &started
		changed = true
		s.Restarts, s.StartedAt = e.Restarts, e.StartedAt
	}
	// One observation may cover several restarts by the restart policy.
	s.Restarts = max(s.Restarts, ctr.RestartCount)
	if ctr.Up() {
		// Recorded when it was stopped, before something started it again.
		s.ExitCode = nil
	}
	if e.Input != nil && ctr.Up() {
		// A restart the control service could not deliver to, such as one
		// after the control service itself restarted, leaves the launcher
		// waiting and the service's command not started.
		waiting, err := c.waiting(ctx, e.ContainerID)
		if err != nil && !dockerengine.IsNotFound(err) {
			return s, changed, c.engineFailure(err)
		}
		if waiting {
			s.Reason = "started again and waits for its values, which the control service does not hold since it restarted"
			s.Next = c.again(e, e.Input.Select.Args...)
		}
	}
	if ctr.State.Restarting || !ctr.State.Running && ctr.State.Status == "exited" {
		code := ctr.State.ExitCode
		s.ExitCode = &code
		if s.Reason == "" && ctr.State.OOMKilled {
			s.Reason = "last " + ctr.Exit()
		}
		s.Next = c.guide("project", "logs", e.Command)
	}
	if ctr.State.Health != nil && ctr.Health() == "unhealthy" {
		s.Next = c.guide("project", "logs", e.Command)
	}
	return s, changed, nil
}

func (c *Controller) unrecorded(ctx context.Context, state ProjectState, managed []string) ([]Unrecorded, error) {
	out := []Unrecorded{}
	recorded := map[string]bool{}
	// A create whose answer was lost is known by its name.
	pending := map[string]bool{}
	executions, err := c.Store.Executions()
	if err != nil {
		return out, err
	}
	known := map[string]bool{}
	for _, service := range managed {
		known[service] = true
	}
	for _, e := range executions {
		if e.ContainerID != "" {
			recorded[e.ContainerID] = true
		} else if unfinished(e) {
			pending[e.RequestID+"\n"+e.Service] = true
		}
		known[e.Service] = true
	}
	elsewhere, err := c.Store.Elsewhere()
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	for _, labels := range []map[string]string{{dockerspec.OwnerProject: c.Project}, {dockerspec.LabelProject: c.Project}} {
		list, err := c.Engine.ListContainers(ctx, labels)
		if err != nil {
			return out, c.engineFailure(err)
		}
		for _, ctr := range list {
			if recorded[ctr.ID] || seen[ctr.ID] {
				continue
			}
			if pending[ctr.Labels[dockerspec.OwnerRequest]+"\n"+ctr.Labels[dockerspec.OwnerService]] && c.ownLabel(ctr.Labels[dockerspec.OwnerProfile]) {
				continue
			}
			service := ctr.Labels[dockerspec.OwnerService]
			reason := "carries the Devtools labels of this project"
			if service == "" {
				service = ctr.Labels[dockerspec.LabelService]
				if !known[service] || ctr.Labels[dockerspec.LabelOneoff] == "True" {
					continue
				}
				reason = "was created by Compose for the managed service " + service
			}
			seen[ctr.ID] = true
			u := Unrecorded{Kind: "container", ID: ctr.ID, Service: service, Reason: reason, Next: []string{"docker", "container", "rm", "-f", "-v", ctr.ID}}
			if profile, ok := elsewhere.Containers[ctr.ID]; ok {
				// Removing it lets this profile start its own; the other
				// profile starts a new container when it runs the service.
				u.Profile, u.Reason = profile.Display(), c.foreign(profile)+" and serves "+service+" in this project"
			}
			out = append(out, u)
		}
	}
	volumes, err := c.Engine.ListVolumes(ctx, map[string]string{dockerspec.OwnerProject: c.Project})
	if err != nil {
		return out, c.engineFailure(err)
	}
	owned := map[string]bool{}
	for _, v := range state.Volumes {
		owned[v.Name] = true
	}
	sort.Slice(volumes, func(i, j int) bool { return volumes[i].Name < volumes[j].Name })
	for _, v := range volumes {
		if owned[v.Name] || v.Labels[dockerspec.OwnerEngine] != c.EngineID {
			continue
		}
		u := Unrecorded{Kind: "volume", ID: v.Name, Service: v.Labels[dockerspec.OwnerVolume], Reason: "is a Devtools volume of this project with no record, such as one left by `docker compose down -v`; its data stays until you remove it", Next: []string{"docker", "volume", "rm", v.Name}}
		if profile, ok := elsewhere.Volumes[v.Name]; ok {
			u.Profile = profile.Display()
			if c.earlier(profile) {
				u.Reason = c.foreign(profile) + "; no profile uses it now, and its data stays until you remove it"
			} else {
				// That profile uses it again when it runs the service.
				u.Reason, u.Next = c.foreign(profile)+"; its data stays for that profile", []string{}
			}
		}
		out = append(out, u)
	}
	return out, nil
}

// ReportOnce returns unrecorded volumes not reported before and remembers
// them, so the controller reports each one once. While a request runs it
// reports nothing and the next call catches up, so a status check never
// waits for a long start. Volumes some profile's records name are its own
// and not reported here.
func (c *Controller) ReportOnce(ctx context.Context) ([]Unrecorded, error) {
	if !c.mu().TryLock() {
		return nil, nil
	}
	defer c.mu().Unlock()
	state, err := c.Store.Project(c.Project, c.EngineID)
	if err != nil {
		return nil, err
	}
	all, err := c.unrecorded(ctx, state, nil)
	if err != nil {
		return nil, err
	}
	var fresh []Unrecorded
	for _, u := range all {
		if u.Kind == "volume" && u.Profile == "" && !contains(state.Reported, u.ID) {
			fresh = append(fresh, u)
			state.Reported = append(state.Reported, u.ID)
		}
	}
	if len(fresh) > 0 {
		return fresh, c.Store.SaveProject(state)
	}
	return nil, nil
}

// Logs writes the output of a command's current container, or of its last
// job when the container is gone.
//
// The output of a container that received secret values is masked with the
// values this service delivered or, after the service restarted, with
// the input given for its service when it is of the same version: the
// values the devtools service read again.
func (c *Controller) Logs(ctx context.Context, command string, tail int, inputs map[string]dockerlaunch.Input, stdout, stderr io.Writer) error {
	if err := c.resolve(false); err != nil {
		return err
	}
	state, err := c.Store.Project(c.Project, c.EngineID)
	if err != nil {
		return err
	}
	target, err := c.current(state, command)
	if err != nil {
		return err
	}
	if target == nil {
		executions, err := c.Store.Executions()
		if err != nil {
			return err
		}
		for i := range executions {
			if c.runs(command, executions[i]) && executions[i].Reason != "dependency" {
				target = &executions[i]
				break
			}
		}
	}
	if target == nil {
		return &Failure{Code: "execution_not_found", Message: command + " has not run in Docker mode yet", Next: c.guide("project", "up", command)}
	}
	// A removed container left only its recorded output, masked already.
	if target.ContainerID != "" && !target.Removed {
		var patterns [][]byte
		if target.Input != nil && target.Input.Secret {
			in, ok := c.Inputs.get(target.ContainerID)
			given := inputs[target.Service]
			if !ok && given.Version != "" && given.Version == target.Input.Version {
				in, ok = given, true
			}
			if !ok {
				if given.Version != "" && target.Kind == dockerspec.KindJob {
					return &Failure{Code: "redaction_unavailable", Message: "the values of " + command + " changed after it started, so Devtools cannot mask its output; it keeps the output only if it can mask it when the job ends"}
				}
				if given.Version != "" {
					return &Failure{Code: "redaction_unavailable", Message: "the values of " + command + " changed after it started, so Devtools cannot mask its logs; replace it to apply them", Next: append(c.guide("project", "up", command), target.Input.Select.Args...)}
				}
				if c.named(target) == "" {
					return &Failure{Code: "redaction_unavailable", Message: "the logs of " + command + " are masked with its secret values, and devtools.toml no longer has a command that reads them; add it again to see the logs, or stop the service", Next: c.again(target)}
				}
				return &Failure{Code: "redaction_unavailable", Message: "the logs of " + command + " are masked with its secret values; unlock the vault and ask again", Next: c.guide("vault", "unlock")}
			}
			patterns = in.Patterns
		}
		err := c.logs(ctx, target, tail, patterns, stdout, stderr)
		if err == nil || !dockerengine.IsNotFound(err) {
			if err != nil {
				return c.engineFailure(err)
			}
			return nil
		}
	}
	if target.Logs != nil {
		_, _ = io.WriteString(stdout, target.Logs.Stdout)
		_, _ = io.WriteString(stderr, target.Logs.Stderr)
		return nil
	}
	return &Failure{Code: "logs_unavailable", Message: fmt.Sprintf("the container of %s is gone and left no recorded output", command), Next: c.guide("project", "status", command)}
}
