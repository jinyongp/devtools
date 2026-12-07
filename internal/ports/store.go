// Package ports persists local TCP assignments and execution-location identities.
package ports

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
)

type Instance struct {
	Profile   string  `json:"profile"`
	ID        string  `json:"instance_id"`
	Alias     *string `json:"alias"`
	Directory string  `json:"directory"`
}
type Assignment struct {
	Instance
	Name string `json:"name"`
	Port int    `json:"port"`
}
type Reservation struct {
	Name string `json:"name"`
	Port int    `json:"port"`
}
type State struct {
	readIndex    *registryReadIndex
	profileRoot  string
	Version      int           `json:"version"`
	Instances    []Instance    `json:"instances"`
	Assignments  []Assignment  `json:"assignments"`
	Reservations []Reservation `json:"reservations"`
	Network      *NetworkState `json:"network,omitempty"`
}

type NetworkState struct {
	Listeners   []network.Listener    `json:"listeners"`
	Routes      []network.GlobalRoute `json:"routes"`
	Activations []network.Activation  `json:"activations"`
	Pins        []network.Pin         `json:"pins"`
}
type AvailabilityProbe func(int) (bool, *protocol.Error)

type Store struct {
	Directory string
	Probe     AvailabilityProbe
	Owner     RunOwner
	// InspectFailure runs after the registry lock is released. Higher layers
	// can authenticate execution control without coupling ports to services.
	InspectFailure func(context.Context, *protocol.Error) *protocol.Error
}

func fail(code string) *protocol.Error {
	return ConditionError(code)
}

// ConditionError keeps CLI and store failures for the same port condition aligned.
func ConditionError(code string) *protocol.Error {
	exit := 3
	if code == "invalid_argument" {
		exit = 2
	}
	if code == "io_error" {
		exit = 1
	}
	message := map[string]string{
		"port_run_active":     "The service already has an active run claim.",
		"instance_not_found":  "The selected project instance does not exist. Inspect instance list in the same store.",
		"port_not_found":      "The selected port assignment does not exist. Inspect port list for the selected project.",
		"listener_not_found":  "The selected listener is not configured. Inspect proxy status or configure the listener first.",
		"route_not_found":     "The selected route does not exist. Inspect proxy list in the same store.",
		"pinned":              "An exposure still owns this resource. Stop the exposure to release its pin.",
		"port_in_use":         "The requested port is unavailable. Check its allocation and TCP occupancy, or select a different port.",
		"host_conflict":       "Another route already uses this host and listener. Inspect the route declarations before changing them.",
		"activation_required": "The route needs current network preparation. Activate it before running the selected command.",
		"invalid_argument":    "The port or listener input is invalid. Check its option combinations and address range.",
	}[code]
	if message == "" {
		message = "Port operation could not satisfy the requested condition."
	}
	return protocol.NewError(code, message, exit, nil)
}
func storageError(causes ...error) *protocol.Error {
	var cause error
	if len(causes) != 0 {
		cause = causes[0]
	}
	return protocol.WithStorageDetails(protocol.NewError("io_error", "Cannot access private port storage or inspect local ports.", 1, nil), "ports", "access_storage", "port_store", cause)
}
func empty() *State {
	return &State{Version: 1, Instances: []Instance{}, Assignments: []Assignment{}, Reservations: []Reservation{}}
}
func private(f *os.File) bool {
	return platformfs.CheckFile(f) == nil
}
func (s Store) Read() (*State, *protocol.Error) {
	var root string
	if filepath.Base(s.Directory) == "ports" {
		root = filepath.Dir(s.Directory)
	}
	blank := func() *State {
		st := empty()
		st.profileRoot = root
		return st
	}
	_, e := os.Lstat(s.Directory)
	if errors.Is(e, os.ErrNotExist) {
		return blank(), nil
	}
	if e != nil {
		return nil, storageError(e)
	}
	if e := platformfs.CheckDirectory(s.Directory); e != nil {
		return nil, storageError(e)
	}
	f, e := platformfs.OpenPrivate(filepath.Join(s.Directory, "registry.json"), os.O_RDONLY, 0)
	if errors.Is(e, os.ErrNotExist) {
		return blank(), nil
	}
	if e != nil {
		return nil, storageError(e)
	}
	defer f.Close()
	if e := platformfs.CheckFile(f.File); e != nil {
		return nil, storageError(e)
	}
	if info, err := f.Stat(); err != nil || info.Size() > registryDocumentLimit {
		return nil, fail("invalid_storage")
	}
	d := json.NewDecoder(io.LimitReader(f, registryDocumentLimit))
	d.DisallowUnknownFields()
	var st State
	if d.Decode(&st) != nil || d.Decode(new(any)) != io.EOF {
		return nil, fail("invalid_storage")
	}
	index, ok := st.validatedIndex()
	if !ok {
		return nil, fail("invalid_storage")
	}
	st.readIndex = index
	st.profileRoot = root
	return &st, nil
}
func (state *State) valid() bool {
	_, ok := state.validatedIndex()
	return ok
}

func (state *State) validatedIndex() (*registryReadIndex, bool) {
	st := *state
	st.readIndex = buildRegistryReadIndex(state)
	if st.Version < 1 || st.Version > registryVersion || st.Instances == nil || st.Assignments == nil || st.Version >= 2 && st.Reservations == nil || st.Version == 1 && len(st.Reservations) != 0 || st.Version < 3 && st.Network != nil || st.Version == 3 && st.Network == nil {
		return nil, false
	}
	index := st.readIndex
	if len(index.instances) != len(st.Instances) || len(index.directories) != len(st.Instances) || len(index.assignments) != len(st.Assignments) || len(index.reservations) != len(st.Reservations) {
		return nil, false
	}
	aliasCount := 0
	nums := map[int]bool{}
	for _, i := range st.Instances {
		b, e := hex.DecodeString(i.ID)
		if e != nil || len(b) != 16 || !project.ValidProfile(i.Profile) || !filepath.IsAbs(i.Directory) {
			return nil, false
		}
		if i.Alias != nil {
			aliasCount++
			if !project.ValidProfile(*i.Alias) {
				return nil, false
			}
		}
	}
	if aliasCount != len(index.aliases) {
		return nil, false
	}
	for _, a := range st.Assignments {
		i := st.ByID(a.ID)
		if i == nil || i.Profile != a.Profile || i.Directory != a.Directory || !sameAlias(i.Alias, a.Alias) || !project.ValidProfile(a.Name) || a.Port < 1 || a.Port > 65535 || nums[a.Port] {
			return nil, false
		}
		nums[a.Port] = true
	}
	for _, reservation := range st.Reservations {
		if !project.ValidProfile(reservation.Name) || reservation.Port < 1 || reservation.Port > 65535 || nums[reservation.Port] {
			return nil, false
		}
		nums[reservation.Port] = true
	}
	if !st.validNetwork() {
		return nil, false
	}
	return index, true
}
func sameAlias(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func (s Store) Update(ctx context.Context, fn func(*State) (bool, *protocol.Error)) *protocol.Error {
	return s.update(ctx, fn, nil)
}

// RegistryStamp is available with the registry lock held by the caller.
func (s Store) RegistryStamp() (string, *protocol.Error) {
	stamp, err := platformfs.PrivateStamp(filepath.Join(s.Directory, "registry.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "absent", nil
	}
	if err != nil {
		return "", storageError(err)
	}
	return stamp, nil
}

// UpdateWithProof records the state before and after publication while the
// normal registry writer lock is held, including when the update is a no-op.
func (s Store) UpdateWithProof(ctx context.Context, change func(*State, string) (bool, *protocol.Error), committed func(string) *protocol.Error) *protocol.Error {
	return s.update(ctx, func(st *State) (bool, *protocol.Error) {
		stamp, e := s.RegistryStamp()
		if e != nil {
			return false, e
		}
		return change(st, stamp)
	}, func() *protocol.Error {
		stamp, e := s.RegistryStamp()
		if e != nil {
			return e
		}
		return committed(stamp)
	})
}

func (s Store) update(ctx context.Context, fn func(*State) (bool, *protocol.Error), committed func() *protocol.Error) *protocol.Error {
	finish := progress.Begin(ctx, "Waiting for the port registry")
	l, e := s.lock(ctx, "registry.lock", true, true)
	finish()
	if e != nil {
		if e.Code == "deadline_exceeded" || e.Code == "canceled" {
			e.Message = "Execution canceled while waiting for the port registry."
			if e.Code == "deadline_exceeded" {
				e.Message = "Timed out waiting for the port registry."
			}
			e.Details = map[string]any{"phase": "prepare", "effects": "none", "facts": map[string]any{"resource": "port registry"}}
		}
		return e
	}
	defer l.Close()
	st, e := s.Read()
	if e != nil {
		return e
	}
	pinned := st.pinnedProjections()
	st.readIndex = nil
	changed, e := fn(st)
	if e != nil {
		return e
	}
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return condition
	}
	if !changed {
		if committed != nil {
			return committed()
		}
		return nil
	}
	if st.profileRoot != "" {
		registry, failure := profilekey.ReadRegistry(st.profileRoot)
		if failure != nil {
			return failure
		}
		for _, instance := range st.Instances {
			if registry.Resolve(instance.Profile).Storage != instance.Profile {
				return protocol.NewError("profile_storage_conflict", "A port instance uses a reserved profile name as its storage address.", 3, map[string]any{"profile": instance.Profile})
			}
		}
	}
	st.joinAssignments()
	conflicts := map[string]bool{}
	for id, current := range st.pinnedProjections() {
		if previous, existed := pinned[id]; existed && previous != current {
			conflicts[id] = true
		}
	}
	if len(conflicts) != 0 {
		return st.pinConflict(func(pin network.Pin) bool { return conflicts[pin.ID] })
	}
	if st.Version == 1 {
		st.Version = 2
		if st.Reservations == nil {
			st.Reservations = []Reservation{}
		}
	}
	if !st.valid() {
		return fail("invalid_storage")
	}
	st.Version = registryVersion
	b, err := json.Marshal(st)
	if err != nil {
		return storageError()
	}
	if len(b) > registryDocumentLimit {
		return fail("invalid_storage")
	}
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return condition
	}
	if e := s.publishRegistry(ctx, b); e != nil {
		return e
	}
	if committed != nil {
		return committed()
	}
	return nil
}

// LockRegistry serializes discovery and name publication with instance creation.
func (s Store) LockRegistry(ctx context.Context) (func(), *protocol.Error) {
	lock, failure := s.lock(ctx, "registry.lock", true, true)
	if failure != nil {
		return nil, failure
	}
	return func() { _ = lock.Close() }, nil
}

func (st *State) ByID(id string) *Instance {
	if st.readIndex != nil {
		if n, ok := st.readIndex.instances[id]; ok {
			return &st.Instances[n]
		}
		return nil
	}
	for n := range st.Instances {
		if st.Instances[n].ID == id {
			return &st.Instances[n]
		}
	}
	return nil
}
func (st *State) Find(profile, selector, dir string) *Instance {
	if st.readIndex != nil {
		if len(selector) > 3 && selector[:3] == "id:" {
			if i := st.ByID(selector[3:]); i != nil && i.Profile == profile {
				return i
			}
			return nil
		}
		indices, key := st.readIndex.aliases, [2]string{profile, selector}
		if selector == "" {
			indices, key = st.readIndex.directories, [2]string{profile, dir}
		}
		if n, ok := indices[key]; ok {
			return &st.Instances[n]
		}
		return nil
	}
	for n := range st.Instances {
		i := &st.Instances[n]
		if i.Profile == profile && (selector != "" && (selector == "id:"+i.ID || i.Alias != nil && selector == *i.Alias) || selector == "" && i.Directory == dir) {
			return i
		}
	}
	return nil
}
func (st *State) Register(profile, dir string) (*Instance, *protocol.Error) {
	st.readIndex = nil
	if i := st.Find(profile, "", dir); i != nil {
		return i, nil
	}
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return nil, storageError()
	}
	st.Instances = append(st.Instances, Instance{Profile: profile, ID: hex.EncodeToString(b), Directory: dir})
	return &st.Instances[len(st.Instances)-1], nil
}
func (st *State) Get(id, name string) *Assignment {
	if st.readIndex != nil {
		if n, ok := st.readIndex.assignments[[2]string{id, name}]; ok {
			return &st.Assignments[n]
		}
		return nil
	}
	for n := range st.Assignments {
		if st.Assignments[n].ID == id && st.Assignments[n].Name == name {
			return &st.Assignments[n]
		}
	}
	return nil
}
func (st *State) Reservation(name string) *Reservation {
	if st.readIndex != nil {
		if n, ok := st.readIndex.reservations[name]; ok {
			return &st.Reservations[n]
		}
		return nil
	}
	for index := range st.Reservations {
		if st.Reservations[index].Name == name {
			return &st.Reservations[index]
		}
	}
	return nil
}

func runLock(id, name string) string {
	legacy := "run-" + id + "-" + hex.EncodeToString([]byte(name)) + ".lock"
	if len(legacy) <= 255 {
		return legacy
	}
	digest := sha256.Sum256([]byte(name))
	return "run-" + id + "-" + hex.EncodeToString(digest[:]) + ".lock"
}
func (s Store) Active(ctx context.Context, id, name string) *protocol.Error {
	f, e := s.lock(ctx, runLock(id, name), false, false)
	if f != nil {
		f.Close()
	}
	return e
}
func (s Store) Claim(ctx context.Context, id string, names []string) (func(), *protocol.Error) {
	files := []io.Closer{}
	release := func() {
		for _, f := range files {
			clearRunOwner(f)
			f.Close()
		}
	}
	for _, name := range names {
		f, e := s.lock(ctx, runLock(id, name), false, true)
		if e != nil {
			if e.Code == "port_run_active" {
				facts, _ := e.Details["facts"].(map[string]any)
				facts["service"], facts["instance_id"] = name, id
			}
			release()
			return nil, e
		}
		files = append(files, f)
		publishRunOwner(f, s.Owner)
	}
	return release, nil
}
