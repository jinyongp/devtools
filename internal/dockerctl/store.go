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
	"strings"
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
	// Volumes maps each Compose volume key to the engine volume it uses. A
	// bound project folder maps to itself, as ./PATH.
	Volumes map[string]string `json:"volumes,omitempty"`
	// Empty names the bound folders that held nothing before the container
	// was created.
	Empty []string `json:"empty,omitempty"`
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
	// Logs keeps the output of a finished job whose container was removed,
	// with the secret values of its input masked.
	Logs *JobLogs `json:"logs,omitempty"`
	// Input is set for a service that receives profile values.
	Input *InputRecord `json:"input,omitempty"`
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
	// Pending is set until the engine confirmed the create.
	Pending bool `json:"pending,omitempty"`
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
	// DBAuth follows, by service, the password a PostgreSQL data volume
	// was initialized with.
	DBAuth map[string]DBAuthRecord `json:"db_auth,omitempty"`
}

// DBAuthRecord names the stored value a PostgreSQL data volume was
// initialized with and the one the profile holds now, by identity and
// version, never by value. The database keeps the first until it is told
// otherwise.
type DBAuthRecord struct {
	Volume      string            `json:"volume"`
	Auth        dockerspec.DBAuth `json:"auth"`
	Initialized string            `json:"initialized"`
	Current     string            `json:"current"`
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
// controller-state volume. A store made by ProfileStore keeps one profile's
// records and knows where the other profiles keep theirs.
type Store struct {
	Root string
	// Base holds the records of every profile; empty for a lone store.
	Base string
	// Identity is the profile this store records for.
	Identity Identity
}

// Identity names the Devtools profile a request comes from. A backup
// restore gives a profile a new ID and storage generation even under the
// same name, so records kept by them never let a restored profile take the
// containers and volumes of the profile it was copied from as its own.
type Identity struct {
	// Profile is the storage name, which a profile rename keeps.
	Profile string `json:"profile"`
	// Name is the name the user sees, for messages.
	Name              string `json:"name,omitempty"`
	ProfileID         string `json:"profile_id,omitempty"`
	StorageGeneration string `json:"storage_generation,omitempty"`
	// ReadAt is when the request read the identity. A request without an ID
	// follows records that moved to an ID only when it read before the move.
	ReadAt time.Time `json:"-"`
}

// Display is the name messages use.
func (i Identity) Display() string {
	if i.Name != "" {
		return i.Name
	}
	return i.Profile
}

// Key names the profile's record directory and its resource label.
func (i Identity) Key() string {
	if i.ProfileID == "" {
		sum := sha256.Sum256([]byte("unset\n" + i.Profile))
		return "unset-" + hex.EncodeToString(sum[:8])
	}
	sum := sha256.Sum256([]byte(i.ProfileID + "\n" + i.StorageGeneration))
	return hex.EncodeToString(sum[:16])
}

// ErrIdentity rejects a request that names no complete profile identity.
var ErrIdentity = errors.New("the request names no complete profile identity")

// Valid reports a usable identity: a profile name, and an ID only together
// with its storage generation.
func (i Identity) Valid() bool {
	return i.Profile != "" && len(i.Profile) <= 128 && (i.ProfileID == "") == (i.StorageGeneration == "")
}

// forward is left where a profile's name-keyed records were before they
// moved to its ID, so a request that read the profile before it had the ID
// still finds them. A request that reads no ID after the move, such as one
// from a backup without values restored under the name, starts its own.
type forward struct {
	Key     string    `json:"key"`
	MovedAt time.Time `json:"moved_at"`
}

// locate finds a profile's records. moveFrom is set when the profile now has
// an ID and its records are still under its name.
func locate(base string, id Identity) (root, moveFrom string, stored Identity, err error) {
	profiles := filepath.Join(base, "profiles")
	unset := filepath.Join(profiles, Identity{Profile: id.Profile}.Key())
	if id.ProfileID == "" {
		var f forward
		ok, err := read(unset+".moved", &f)
		if err != nil || !ok || id.ReadAt.IsZero() || !id.ReadAt.Before(f.MovedAt) {
			return unset, "", id, err
		}
		root = filepath.Join(profiles, f.Key)
		ok, err = read(filepath.Join(root, "profile.json"), &stored)
		if err == nil && (!ok || !stored.Valid() || stored.Key() != f.Key) {
			err = fmt.Errorf("the records %s that profile %s moved to are missing", f.Key, id.Display())
		}
		if err != nil {
			return "", "", id, err
		}
		stored.Name = id.Name
		return root, "", stored, nil
	}
	root = filepath.Join(profiles, id.Key())
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		return root, "", id, err
	}
	if _, err := os.Lstat(unset); err == nil {
		return root, unset, id, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", id, err
	}
	return root, "", id, nil
}

// ProfileStore returns the store of one profile under base for a request
// that may change records; the caller holds the records lock. A profile has
// no ID until it stores its first value: the records it made before then
// move to its ID the first time a request carries one, and a request that
// read the profile before then follows them.
func ProfileStore(base string, id Identity) (Store, error) {
	if !id.Valid() {
		return Store{}, ErrIdentity
	}
	root, moveFrom, stored, err := locate(base, id)
	if err != nil {
		return Store{}, err
	}
	profiles := filepath.Join(base, "profiles")
	for _, dir := range []string{base, profiles} {
		if err := tasks.PrivateDir(dir); err != nil {
			return Store{}, err
		}
	}
	if moveFrom != "" {
		// The forward goes first: interrupted before the rename, the next
		// request with the ID moves the records again, and one without it
		// fails on the missing target instead of starting empty.
		if err := tasks.WritePrivate(moveFrom+".moved", forward{Key: id.Key(), MovedAt: time.Now().UTC()}); err != nil {
			return Store{}, err
		}
		if err := os.Rename(moveFrom, root); err != nil {
			return Store{}, err
		}
	}
	s := Store{Root: root, Base: base, Identity: stored}
	if _, err := s.dir(); err != nil {
		return Store{}, err
	}
	// The display name is written each time, so it follows a profile rename.
	return s, tasks.WritePrivate(filepath.Join(s.Root, "profile.json"), stored)
}

// PeekStore returns the store a read finds for the profile without changing
// anything: records still under the profile's name are read from there.
func PeekStore(base string, id Identity) (Store, error) {
	if !id.Valid() {
		return Store{}, ErrIdentity
	}
	root, moveFrom, stored, err := locate(base, id)
	if err != nil {
		return Store{}, err
	}
	if moveFrom != "" {
		root = moveFrom
	}
	return Store{Root: root, Base: base, Identity: stored}, nil
}

// Elsewhere maps the containers and volumes that other profiles recorded to
// the names of those profiles.
type Elsewhere struct {
	Containers map[string]Identity
	Volumes    map[string]Identity
	// Folders maps each bound project folder to when another profile last
	// started a container on it.
	Folders map[string]time.Time
	// Bound are the executions of other profiles that may still have a
	// container.
	Bound []Execution
}

// Elsewhere reads the records of every other profile under Base.
func (s Store) Elsewhere() (Elsewhere, error) {
	out := Elsewhere{Containers: map[string]Identity{}, Volumes: map[string]Identity{}, Folders: map[string]time.Time{}}
	if s.Base == "" {
		return out, nil
	}
	profiles := filepath.Join(s.Base, "profiles")
	entries, err := os.ReadDir(profiles)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	for _, entry := range entries {
		root := filepath.Join(profiles, entry.Name())
		if !entry.IsDir() || root == s.Root {
			continue
		}
		var id Identity
		if _, err := read(filepath.Join(root, "profile.json"), &id); err != nil {
			return out, err
		}
		other := Store{Root: root}
		executions, err := other.Executions()
		if err != nil {
			return out, err
		}
		for _, e := range executions {
			if e.ContainerID != "" {
				out.Containers[e.ContainerID] = id
			}
			if !e.gone() {
				out.Bound = append(out.Bound, e)
			}
			for _, name := range e.Volumes {
				if e.StartedAt != nil && strings.HasPrefix(name, ".") && e.StartedAt.After(out.Folders[name]) {
					out.Folders[name] = *e.StartedAt
				}
			}
		}
		var state ProjectState
		if _, err := read(filepath.Join(root, "project.json"), &state); err != nil {
			return out, err
		}
		for _, v := range state.Volumes {
			out.Volumes[v.Name] = id
		}
	}
	return out, nil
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
