package dockerctl

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"github.com/jinyongp/devtools/internal/dockerspec"
	"github.com/jinyongp/devtools/internal/tasks"
)

// Execution is the creation record of one managed container. It is written
// before every engine call that creates, starts, stops, or removes the
// container, so a lost response is settled by observing the same container.
type Execution struct {
	ID        string          `json:"id"`
	RequestID string          `json:"request_id"`
	Command   string          `json:"command"`
	Service   string          `json:"service"`
	Kind      dockerspec.Kind `json:"kind"`
	Spec      dockerspec.Spec `json:"spec"`
	// Name is the container name derived from the request; ContainerID is
	// empty until the create call is answered or observed.
	Name        string `json:"name"`
	ContainerID string `json:"container_id,omitempty"`
	// Volumes maps each Compose volume key to the engine volume it uses.
	Volumes map[string]string `json:"volumes,omitempty"`
	// Filled is set once the sources are copied into the created container.
	Filled bool `json:"filled,omitempty"`
	// Removed is set once the engine confirmed the container is gone.
	Removed bool `json:"removed,omitempty"`
	// ReadyTimeout is the readiness wait the request asked for, if any.
	ReadyTimeout time.Duration `json:"ready_timeout,omitempty"`
	// Intent is the engine call in flight: create, start, stop, or remove.
	Intent     string     `json:"intent,omitempty"`
	IntentAt   *time.Time `json:"intent_at,omitempty"`
	Phase      string     `json:"phase"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	PreviousID string     `json:"previous_id,omitempty"`
	// Restarts counts starts observed after Devtools started the container,
	// such as a Compose Watch sync+restart.
	Restarts int `json:"restarts,omitempty"`
	// Logs keeps the output of a finished job whose container was removed.
	Logs *JobLogs `json:"logs,omitempty"`
}

// JobLogs is the bounded output a job left before its container was removed.
type JobLogs struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Phases of an execution.
const (
	PhasePreparing = "preparing"
	PhaseCreated   = "created"
	PhaseRunning   = "running"
	PhaseExited    = "exited"
	PhaseStopped   = "stopped"
	PhaseFailed    = "failed"
	// PhaseRemovedOutside is a recorded container the engine no longer has.
	PhaseRemovedOutside = "removed_outside"
)

// VolumeRecord is a Devtools volume this project created for a Compose
// volume key. It outlives the containers that mount it.
type VolumeRecord struct {
	Key       string    `json:"key"`
	Name      string    `json:"name"`
	RequestID string    `json:"request_id"`
	CreatedAt time.Time `json:"created_at"`
}

// ProjectState points at the current execution of each service and the
// volumes the project owns.
type ProjectState struct {
	Project  string                  `json:"project"`
	Engine   string                  `json:"engine"`
	Services map[string]string       `json:"services"`
	Volumes  map[string]VolumeRecord `json:"volumes"`
	// Reported lists unrecorded volumes already reported once.
	Reported []string `json:"reported,omitempty"`
}

// Receipt makes a request ID replayable: a finished request returns the same
// result, and an unfinished one resumes from its executions.
type Receipt struct {
	RequestID   string          `json:"request_id"`
	Fingerprint string          `json:"fingerprint"`
	Op          string          `json:"op"`
	Executions  []string        `json:"executions"`
	Done        bool            `json:"done"`
	Result      json.RawMessage `json:"result,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
}

// Store keeps controller records under one private directory on the
// controller-state volume.
type Store struct {
	Root string
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidRequestID accepts lowercase UUIDs, the form request IDs use.
func ValidRequestID(id string) bool { return uuidPattern.MatchString(id) }

// ExecutionID derives a stable ID for one service of a request, so a retried
// request finds the same container name.
func ExecutionID(request, service string) string {
	sum := sha256.Sum256([]byte(request + "\n" + service))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (s Store) dir(parts ...string) (string, error) {
	path := filepath.Join(append([]string{s.Root}, parts...)...)
	for _, p := range []string{s.Root, path} {
		if err := tasks.PrivateDir(p); err != nil {
			return "", err
		}
	}
	return path, nil
}

func read(path string, v any) (bool, error) {
	err := tasks.ReadPrivate(path, v)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s Store) Project(project, engine string) (ProjectState, error) {
	state := ProjectState{Project: project, Engine: engine, Services: map[string]string{}, Volumes: map[string]VolumeRecord{}}
	if _, err := read(filepath.Join(s.Root, "project.json"), &state); err != nil {
		return state, err
	}
	if state.Project != project || state.Engine != engine {
		return state, fmt.Errorf("controller state belongs to project %q on engine %s, not %q on %s", state.Project, state.Engine, project, engine)
	}
	if state.Services == nil {
		state.Services = map[string]string{}
	}
	if state.Volumes == nil {
		state.Volumes = map[string]VolumeRecord{}
	}
	return state, nil
}

func (s Store) SaveProject(state ProjectState) error {
	if _, err := s.dir(); err != nil {
		return err
	}
	sort.Strings(state.Reported)
	return tasks.WritePrivate(filepath.Join(s.Root, "project.json"), state)
}

func (s Store) Execution(id string) (Execution, bool, error) {
	var e Execution
	if !uuidPattern.MatchString(id) {
		return e, false, fmt.Errorf("execution ID %q is not a UUID", id)
	}
	ok, err := read(filepath.Join(s.Root, "executions", id+".json"), &e)
	return e, ok, err
}

func (s Store) SaveExecution(e Execution) error {
	dir, err := s.dir("executions")
	if err != nil {
		return err
	}
	return tasks.WritePrivate(filepath.Join(dir, e.ID+".json"), e)
}

// Executions lists every recorded execution, newest first.
func (s Store) Executions() ([]Execution, error) {
	entries, err := os.ReadDir(filepath.Join(s.Root, "executions"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Execution
	for _, entry := range entries {
		id := filepath.Base(entry.Name())
		if filepath.Ext(id) != ".json" {
			continue
		}
		e, ok, err := s.Execution(id[:len(id)-len(".json")])
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s Store) Receipt(id string) (Receipt, bool, error) {
	var r Receipt
	ok, err := read(filepath.Join(s.Root, "requests", id+".json"), &r)
	return r, ok, err
}

func (s Store) SaveReceipt(r Receipt) error {
	dir, err := s.dir("requests")
	if err != nil {
		return err
	}
	return tasks.WritePrivate(filepath.Join(dir, r.RequestID+".json"), r)
}
