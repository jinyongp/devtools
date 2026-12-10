package dockerctl

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

// ServiceStatus is one recorded service as the engine shows it now.
type ServiceStatus struct {
	Command     string     `json:"command"`
	Service     string     `json:"service"`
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
	Reason      string     `json:"reason,omitempty"`
	Next        []string   `json:"next,omitempty"`
}

// Unrecorded is a container or volume that carries this project's labels
// but that Devtools has no record of creating. It is shown, never adopted or
// removed automatically.
type Unrecorded struct {
	Kind    string   `json:"kind"`
	ID      string   `json:"id"`
	Service string   `json:"service,omitempty"`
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
		status.Services = append(status.Services, s)
	}
	status.Unrecorded, err = c.unrecorded(ctx, state, managed)
	return status, err
}

func (c *Controller) observe(ctx context.Context, e *Execution) (ServiceStatus, bool, error) {
	s := ServiceStatus{Command: e.Command, Service: e.Service, ExecutionID: e.ID, ContainerID: e.ContainerID, RequestID: e.RequestID, Image: e.Spec.Image.ID, Reason: e.Reason, Restarts: e.Restarts, StartedAt: e.StartedAt, ExitCode: e.ExitCode}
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
		s.State, s.Reason, s.Next = PhaseRemovedOutside, e.Reason, c.guide("project", "up", e.Command)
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
	if !ctr.State.Running && ctr.State.Status == "exited" {
		code := ctr.State.ExitCode
		s.ExitCode = &code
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
		}
		known[e.Service] = true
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
			out = append(out, Unrecorded{Kind: "container", ID: ctr.ID, Service: service, Reason: reason, Next: []string{"docker", "container", "rm", "-f", "-v", ctr.ID}})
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
		out = append(out, Unrecorded{Kind: "volume", ID: v.Name, Service: v.Labels[dockerspec.OwnerVolume], Reason: "is a Devtools volume of this project with no record, such as one left by `docker compose down -v`; its data stays until you remove it", Next: []string{"docker", "volume", "rm", v.Name}})
	}
	return out, nil
}

// ReportOnce returns unrecorded volumes not reported before and remembers
// them, so the controller reports each one once. While a request runs it
// reports nothing and the next call catches up, so a status check never
// waits for a long start.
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
		if u.Kind == "volume" && !contains(state.Reported, u.ID) {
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
func (c *Controller) Logs(ctx context.Context, command string, tail int, stdout, stderr io.Writer) error {
	state, err := c.Store.Project(c.Project, c.EngineID)
	if err != nil {
		return err
	}
	var target *Execution
	for _, id := range state.Services {
		e, found, err := c.Store.Execution(id)
		if err != nil {
			return err
		}
		if found && e.Command == command {
			target = &e
		}
	}
	if target == nil {
		executions, err := c.Store.Executions()
		if err != nil {
			return err
		}
		for i := range executions {
			if executions[i].Command == command && executions[i].Reason != "dependency" {
				target = &executions[i]
				break
			}
		}
	}
	if target == nil {
		return &Failure{Code: "execution_not_found", Message: command + " has not run in Docker mode yet", Next: c.guide("project", "up", command)}
	}
	if target.ContainerID != "" {
		err := c.Engine.Logs(ctx, target.ContainerID, tail, stdout, stderr)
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
