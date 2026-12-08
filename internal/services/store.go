// Package services manages named executions through authenticated controllers.
package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/archiveproof"
	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/redact"
	"github.com/jinyongp/devtools/internal/retention"
	"github.com/jinyongp/devtools/internal/storageerr"
	"github.com/jinyongp/devtools/internal/tasks"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/vault"
)

type Store struct {
	PrepareInput func(context.Context, Record, *network.ExecutionSnapshot) (execution.Prepared, *protocol.Error)
	Data         string
	IsolatedRoot string
	Build        string
}

func writePrivate(path string, v any) error {
	return writePrivateContext(context.Background(), path, v)
}

func writePrivateContext(ctx context.Context, path string, v any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e := tasks.PrivateDir(filepath.Dir(path)); e != nil {
		return e
	}
	if r, ok := v.(Record); ok && filepath.Base(path) == "record.json" {
		return writeRecord(ctx, path, r)
	}
	if r, ok := v.(receipt); ok {
		return writeReceipt(ctx, path, r)
	}
	return tasks.WritePrivateContext(ctx, path, v)
}

type Record struct {
	controlObserved   bool
	controlBuild      string
	recovery          []recoveryTarget
	Control           ControlStatus        `json:"control"`
	Cleanup           CleanupStatus        `json:"cleanup"`
	Mode              string               `json:"mode,omitempty"`
	DetailRetired     bool                 `json:"-"`
	ValueApply        *ValueApplyStatus    `json:"value_apply,omitempty"`
	AutoOrigin        string               `json:"auto_origin,omitempty"`
	AutoRestarts      []time.Time          `json:"auto_restarts,omitempty"`
	ValueWatch        *ValueWatchStatus    `json:"value_watch,omitempty"`
	InputVersion      *values.InputVersion `json:"input_version,omitempty"`
	Selection         string               `json:"selection,omitempty"`
	BundleOverride    *string              `json:"bundle_override,omitempty"`
	Output            *redact.Plan         `json:"output,omitempty"`
	Outage            bool                 `json:"outage,omitempty"`
	InputSnapshotID   string               `json:"input_snapshot_id,omitempty"`
	LaunchPhase       string               `json:"launch_phase,omitempty"`
	ProxyMode         bool                 `json:"proxy_mode,omitempty"`
	NetworkSnapshotID string               `json:"network_snapshot_id,omitempty"`
	IsolatedRoot      string               `json:"isolated_root,omitempty"`
	ReadyConfigured   bool                 `json:"ready_configured"`
	Readiness         *Readiness           `json:"readiness,omitempty"`
	ID                string               `json:"id"`
	Profile           string               `json:"profile"`
	Instance          string               `json:"instance_id"`
	Directory         string               `json:"directory"`
	Command           string               `json:"command"`
	Env               string               `json:"env"`
	EnvOverride       *string              `json:"env_override"`
	Inject            *bool                `json:"inject,omitempty"`
	Capture           bool                 `json:"capture_logs"`
	CreatedAt         time.Time            `json:"created_at"`
	StartedAt         *time.Time           `json:"started_at"`
	EndedAt           *time.Time           `json:"ended_at"`
	ExitCode          *int                 `json:"exit_code"`
	Reason            string               `json:"reason"`
	State             string               `json:"state"`
	Previous          string               `json:"previous_id,omitempty"`
}

type archiveMarker struct {
	Version    int       `json:"version"`
	ArchiveID  string    `json:"archive_id"`
	ArchivedAt time.Time `json:"archived_at"`
	Profile    string    `json:"profile"`
	EndedAt    time.Time `json:"ended_at"`
	Capture    bool      `json:"capture_logs"`
}

type ArchivedOwner struct {
	Profile    string
	ArchiveID  string
	ArchivedAt time.Time
	EndedAt    *time.Time
	Capture    *bool
	Legacy     bool
}

type ArchivedExecution struct {
	ID    string
	Owner ArchivedOwner
}

type executionStorageState uint8

const (
	executionMissing executionStorageState = iota
	executionActive
	executionArchived
	executionHole
)

type storedExecution struct {
	State  executionStorageState
	Record Record
	Owner  ArchivedOwner
}
type RestartPhase string

const (
	RestartBeforeStop  RestartPhase = "before-stop"
	RestartBeforeStart RestartPhase = "before-start"
)

type Request struct {
	ReplayOnly       bool                                                        `json:"-"`
	lockIdentity     string                                                      `json:"-"`
	AutoGoal         *vault.InputIdentity                                        `json:"auto_goal,omitempty"`
	Bundle           *string                                                     `json:"bundle,omitempty"`
	stopPrevious     func(context.Context) *protocol.Error                       `json:"-"`
	ProxyMode        bool                                                        `json:"proxy_mode,omitempty"`
	Network          *network.ExecutionSnapshot                                  `json:"network,omitempty"`
	Action           string                                                      `json:"action"`
	ID               string                                                      `json:"id,omitempty"`
	Directory        string                                                      `json:"directory,omitempty"`
	Command          string                                                      `json:"command,omitempty"`
	Env              *string                                                     `json:"env,omitempty"`
	Capture          *bool                                                       `json:"capture_logs,omitempty"`
	RequestID        string                                                      `json:"request_id"`
	BeforeStart      func(context.Context) *protocol.Error                       `json:"-"`
	RestartPreflight func(context.Context, Record, RestartPhase) *protocol.Error `json:"-"`
}
type Result struct {
	Item     Record `json:"item"`
	Changed  bool   `json:"changed"`
	Replayed bool   `json:"replayed"`
}
type receipt struct {
	Fingerprint string `json:"fingerprint"`
	Result      Result `json:"result"`
	Done        bool   `json:"done"`
}
type control struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	Token   string `json:"token"`
}

func failure(code string) *protocol.Error {
	exit := 3
	switch code {
	case "invalid_argument":
		exit = 2
	case "canceled":
		exit = 130
	case "execution_failed":
		exit = 126
	}
	message := map[string]string{
		"process_not_found":        "No execution with this ID exists in the selected store. Use process list to inspect available executions.",
		"process_not_running":      "The selected execution is no longer running. Inspect its status before starting new work.",
		"process_active":           "The selected execution is still active. Stop it before changing or removing its resources.",
		"readiness_not_configured": "This execution has no readiness check. Configure readiness and start a new execution before waiting for it.",
		"readiness_unavailable":    "The execution's readiness could not be inspected. Check its current status and captured logs.",
		"logs_disabled":            "This execution did not enable log capture. Enable capture for a new execution to retain its output.",
		"logs_expired":             "The retained output for this execution has expired.",
		"request_conflict":         "This request ID belongs to different process input. Inspect the original request before choosing a new ID.",
		"launch_outcome_unknown":   "The launch result is unknown. Inspect the execution before starting replacement work.",
		"execution_failed":         "The process failed before starting. Inspect its execution status before a new attempt.",
	}[code]
	if message == "" {
		message = "Process operation could not satisfy the requested condition."
	}
	return protocol.NewError(code, message, exit, nil)
}
func storageError(causes ...error) *protocol.Error {
	var cause error
	if len(causes) != 0 {
		cause = causes[0]
	}
	return storageErrorAt("access_storage", cause)
}

// Safe failure metadata retains the operation and numeric OS error without
// exposing a path, record, argv, or control credential.
func storageErrorAt(operation string, cause error) *protocol.Error {
	var required *protocol.Error
	if errors.As(cause, &required) && required.Code == "migration_required" {
		return required
	}
	condition := protocol.WithStorageDetails(protocol.NewError("io_error", "Cannot access private process storage.", 1, nil), "services", operation, "process_store", cause)
	var preparation *maintenance.QueryPreparationError
	if errors.As(cause, &preparation) {
		condition.Details["state"] = preparation.State
		condition.Details["effects"] = "unknown"
		if preparation.Passive {
			condition.Details["effects"] = "none"
		}
		condition.Details["retry"] = "after_dependency_change"
		condition.Details["remedies"] = []protocol.Remedy{{Relation: protocol.SameStoreAction, Argv: []string{"devtools", "doctor", "--storage", "--fix"}, RequiredInputs: []string{}, Effect: "value_write", Message: "Explicitly prepare missing process query locks, then retry this read."}}
	}
	return condition
}

// Failures without an OS error still name the operation that rejected them:
// a stored document that fails validation, or a state devtools produced
// itself that fails its own consistency check.
func corruptStorage(operation string) *protocol.Error {
	return storageErrorAt(operation, storageerr.ErrCorrupt)
}

func invariantStorage(operation string) *protocol.Error {
	return storageErrorAt(operation, storageerr.ErrInvariant)
}

func validID(s string) bool {
	return protocol.ValidUUID(s)
}
func (s Store) root() string                { return filepath.Join(s.Data, "processes") }
func (s Store) path(id, name string) string { return filepath.Join(s.root(), id, name) }

func validRecord(id string, r Record) bool {
	return r.ID == id && project.ValidProfile(r.Profile) && filepath.IsAbs(r.Directory) && (r.Output == nil || r.Output.Valid())
}

func markerOwner(m archiveMarker) ArchivedOwner {
	ended := m.EndedAt
	capture := m.Capture
	return ArchivedOwner{Profile: m.Profile, ArchiveID: m.ArchiveID, ArchivedAt: m.ArchivedAt, EndedAt: &ended, Capture: &capture}
}

func legacyOwner(p archiveproof.Proof) ArchivedOwner {
	return ArchivedOwner{Profile: p.Profile, ArchiveID: p.ArchiveID, ArchivedAt: p.ArchivedAt, Legacy: true}
}

func validMarker(m archiveMarker) bool {
	return m.Version == 1 && validID(m.ArchiveID) && !m.ArchivedAt.IsZero() && project.ValidProfile(m.Profile) && !m.EndedAt.IsZero()
}

func markerMatchesRecord(m archiveMarker, r Record) bool {
	return r.EndedAt != nil && m.Profile == r.Profile && m.EndedAt.Equal(*r.EndedAt) && m.Capture == r.Capture
}

func (s Store) readMarker(id string) (archiveMarker, bool, *protocol.Error) {
	return readExecutionMarker(func(v any) error {
		return tasks.ReadPrivate(s.path(id, "record.archive.json"), v)
	})
}

func readExecutionMarker(read func(any) error) (archiveMarker, bool, *protocol.Error) {
	var marker archiveMarker
	err := read(&marker)
	if errors.Is(err, os.ErrNotExist) {
		return marker, false, nil
	}
	if err != nil {
		return marker, false, storageErrorAt("read_archive_marker", err)
	}
	if !validMarker(marker) {
		return marker, false, corruptStorage("validate_archive_marker")
	}
	return marker, true, nil
}

func (s Store) inspectLocalContext(ctx context.Context, id string) (storedExecution, *protocol.Error) {
	return s.inspectLocalRecord(ctx, id, false)
}

func (s Store) inspectLocalRecord(ctx context.Context, id string, metadataOnly bool) (storedExecution, *protocol.Error) {
	var stored storedExecution
	if !validID(id) {
		return stored, failure("invalid_argument")
	}
	dir := filepath.Join(s.root(), id)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		stored.State = executionMissing
		return stored, nil
	}
	if err != nil {
		return stored, storageErrorAt("inspect_execution_directory", err)
	}
	if !platformfs.DirectoryPrivate(dir, info) {
		// CheckDirectory supplies the platform's safe reason for the rejection.
		cause := platformfs.CheckDirectory(dir)
		if cause == nil {
			cause = storageerr.Wrap("check_security", "private_directory", "public_or_non_directory", platformfs.ErrUnsafe)
		}
		return stored, storageErrorAt("inspect_execution_directory", cause)
	}

	path := s.path(id, "record.json")
	var record Record
	var recordErr error
	if metadataOnly {
		var disk diskRecord
		disk, recordErr = readDiskRecord(path)
		record = disk.Metadata
		record.DetailRetired = disk.RetiredAt != nil
	} else {
		record, recordErr = s.recordAtContext(ctx, path)
	}
	return classifyStoredExecution(id, record, recordErr, func() (archiveMarker, bool, *protocol.Error) {
		return s.readMarker(id)
	})
}

func classifyStoredExecution(id string, record Record, recordErr error, readMarker func() (archiveMarker, bool, *protocol.Error)) (storedExecution, *protocol.Error) {
	var stored storedExecution
	if recordErr != nil && !errors.Is(recordErr, os.ErrNotExist) {
		return stored, storageErrorAt("read_execution_record", recordErr)
	}
	marker, hasMarker, markerErr := readMarker()
	if markerErr != nil {
		return stored, markerErr
	}
	if recordErr == nil {
		if !validRecord(id, record) || hasMarker && !markerMatchesRecord(marker, record) {
			return stored, corruptStorage("validate_execution_record")
		}
		stored.State = executionActive
		stored.Record = record
		if hasMarker {
			stored.Owner = markerOwner(marker)
		}
		return stored, nil
	}
	if hasMarker {
		stored.State = executionArchived
		stored.Owner = markerOwner(marker)
		return stored, nil
	}
	stored.State = executionHole
	return stored, nil
}

func (s Store) legacyProofs(ctx context.Context, ids []string) (map[string]archiveproof.Proof, *protocol.Error) {
	proofs, err := archiveproof.CompletedProcessesContext(ctx, s.Data, ids)
	if err != nil {
		return nil, storageErrorAt("read_archive_proof", err)
	}
	return proofs, nil
}

func (s Store) read(id string) (Record, *protocol.Error) {
	return s.readContext(context.Background(), id)
}

func (s Store) readContext(ctx context.Context, id string) (Record, *protocol.Error) {
	stored, err := s.inspectLocalContext(ctx, id)
	if err != nil {
		return Record{}, err
	}
	switch stored.State {
	case executionActive:
		return stored.Record, nil
	case executionMissing, executionArchived:
		return Record{}, failure("process_not_found")
	case executionHole:
		proofs, proofErr := s.legacyProofs(ctx, []string{id})
		if proofErr != nil {
			return Record{}, proofErr
		}
		if _, ok := proofs[id]; ok {
			return Record{}, failure("process_not_found")
		}
		return Record{}, corruptStorage("resolve_missing_execution_record")
	default:
		return Record{}, invariantStorage("classify_execution")
	}
}

// ArchivedOwner returns durable owner metadata for an archived execution.
// Future cleanup markers preserve ended/capture metadata; legacy proofs only
// preserve the fields that old cleanup archives stored durably.
func (s Store) ArchivedOwner(ctx context.Context, id string) (ArchivedOwner, *protocol.Error) {
	stored, err := s.inspectLocalContext(ctx, id)
	if err != nil {
		return ArchivedOwner{}, err
	}
	switch stored.State {
	case executionArchived:
		return stored.Owner, nil
	case executionHole:
		proofs, proofErr := s.legacyProofs(ctx, []string{id})
		if proofErr != nil {
			return ArchivedOwner{}, proofErr
		}
		if proof, ok := proofs[id]; ok {
			return legacyOwner(proof), nil
		}
		return ArchivedOwner{}, corruptStorage("resolve_missing_execution_record")
	case executionMissing:
		return ArchivedOwner{}, failure("process_not_found")
	default:
		return ArchivedOwner{}, failure("process_active")
	}
}

func recordOwner(record Record) ArchivedOwner {
	capture := record.Capture
	return ArchivedOwner{Profile: record.Profile, EndedAt: record.EndedAt, Capture: &capture}
}

// LogOwner resolves the stable owner metadata used by cleanup log candidates.
// Active ended records and future archive markers share the same owner shape;
// pre-marker archived executions use immutable archive proof metadata.
func (s Store) LogOwner(ctx context.Context, id string) (ArchivedOwner, *protocol.Error) {
	stored, err := s.inspectLocalContext(ctx, id)
	if err != nil {
		return ArchivedOwner{}, err
	}
	switch stored.State {
	case executionActive:
		return recordOwner(stored.Record), nil
	case executionArchived:
		return stored.Owner, nil
	case executionHole:
		proofs, proofErr := s.legacyProofs(ctx, []string{id})
		if proofErr != nil {
			return ArchivedOwner{}, proofErr
		}
		if proof, ok := proofs[id]; ok {
			return legacyOwner(proof), nil
		}
		return ArchivedOwner{}, corruptStorage("resolve_missing_execution_record")
	case executionMissing:
		return ArchivedOwner{}, failure("process_not_found")
	default:
		return ArchivedOwner{}, invariantStorage("classify_execution")
	}
}

// ArchivedExecutions enumerates marker-backed and pre-marker archived process
// directories without contacting supervisors.
func (s Store) ArchivedExecutions(ctx context.Context, profile string) ([]ArchivedExecution, *protocol.Error) {
	items := []ArchivedExecution{}
	if profile != "" && !project.ValidProfile(profile) {
		return nil, failure("invalid_argument")
	}
	entries, err := os.ReadDir(s.root())
	if errors.Is(err, os.ErrNotExist) {
		return items, nil
	}
	if err != nil {
		return nil, storageErrorAt("enumerate_execution_records", err)
	}
	holes := []string{}
	for _, entry := range entries {
		id := entry.Name()
		if !validID(id) {
			continue
		}
		if err := protocol.ContextError(ctx.Err()); err != nil {
			return nil, err
		}
		stored, inspectErr := s.inspectLocalContext(ctx, id)
		if inspectErr != nil {
			return nil, inspectErr
		}
		switch stored.State {
		case executionActive, executionMissing:
			continue
		case executionArchived:
			if profile == "" || stored.Owner.Profile == profile {
				items = append(items, ArchivedExecution{ID: id, Owner: stored.Owner})
			}
		case executionHole:
			holes = append(holes, id)
		default:
			return nil, invariantStorage("classify_execution")
		}
	}
	if len(holes) > 0 {
		proofs, proofErr := s.legacyProofs(ctx, holes)
		if proofErr != nil {
			return nil, proofErr
		}
		for _, id := range holes {
			proof, ok := proofs[id]
			if !ok {
				return nil, corruptStorage("resolve_missing_execution_record")
			}
			owner := legacyOwner(proof)
			if profile == "" || owner.Profile == profile {
				items = append(items, ArchivedExecution{ID: id, Owner: owner})
			}
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, nil
}

func (s Store) WriteArchiveMarker(ctx context.Context, record Record, archiveID string, archivedAt time.Time) *protocol.Error {
	if !validID(record.ID) || !validRecord(record.ID, record) || record.EndedAt == nil || !validID(archiveID) || archivedAt.IsZero() {
		return failure("invalid_argument")
	}
	marker := archiveMarker{
		Version:    1,
		ArchiveID:  archiveID,
		ArchivedAt: archivedAt.UTC(),
		Profile:    record.Profile,
		EndedAt:    record.EndedAt.UTC(),
		Capture:    record.Capture,
	}
	current, err := s.inspectLocalContext(ctx, record.ID)
	if err != nil {
		return err
	}
	if current.State != executionActive || !markerMatchesRecord(marker, current.Record) {
		return failure("revision_conflict")
	}
	if current.Owner.ArchiveID != "" {
		if current.Owner.ArchiveID != archiveID || !current.Owner.ArchivedAt.Equal(marker.ArchivedAt) {
			return failure("revision_conflict")
		}
		return nil
	}
	if err := writePrivateContext(ctx, s.path(record.ID, "record.archive.json"), marker); err != nil {
		return storageErrorAt("write_archive_marker", err)
	}
	return nil
}

func (s Store) RemoveArchiveMarker(ctx context.Context, id, archiveID string) *protocol.Error {
	if !validID(id) || !validID(archiveID) {
		return failure("invalid_argument")
	}
	marker, exists, err := s.readMarker(id)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if marker.ArchiveID != archiveID {
		return failure("revision_conflict")
	}
	record, recordErr := s.recordAtContext(ctx, s.path(id, "record.json"))
	if recordErr == nil {
		if !validRecord(id, record) || !markerMatchesRecord(marker, record) {
			return failure("revision_conflict")
		}
	} else if !errors.Is(recordErr, os.ErrNotExist) {
		return storageErrorAt("read_execution_record", recordErr)
	}
	path := s.path(id, "record.archive.json")
	if removeErr := removePrivateImage(ctx, path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return storageErrorAt("remove_archive_marker", removeErr)
	}

	return nil
}
func (s Store) rpc(ctx context.Context, id, action string) (Record, error) {
	var c control
	var out Record
	if tasks.ReadPrivate(s.path(id, "control.json"), &c) != nil || c.ID != id || !strings.HasPrefix(c.Address, "http://127.0.0.1:") || len(c.Token) != 64 {
		return out, errors.New("unavailable")
	}
	u, parseErr := url.Parse(c.Address)
	if parseErr != nil {
		return out, errors.New("invalid address")
	}
	port, parseErr := strconv.Atoi(u.Port())
	if parseErr != nil || port < 1 || port > 65535 || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return out, errors.New("invalid address")
	}
	req, e := http.NewRequestWithContext(ctx, "POST", c.Address+"/"+action, nil)
	if e != nil {
		return out, e
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	timeout := time.Second
	if action == "check" {
		timeout = 35 * time.Second
	}
	client := http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	response, e := client.Do(req)
	if e != nil {
		return out, e
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return out, errors.New("unavailable")
	}
	// Delivery references can exceed the old 64 KiB control bound for 1,000
	// values. Keep the same ceiling as their already bounded launcher frame.
	e = json.NewDecoder(io.LimitReader(response.Body, vault.MaxFrameBytes)).Decode(&out)
	if out.ID != id {
		return out, errors.New("identity mismatch")
	}
	out.controlObserved = e == nil
	out.controlBuild = response.Header.Get("X-Devtools-Build")
	return out, e
}
func (s Store) statusRecord(ctx context.Context, r Record) (result Record, condition *protocol.Error) {
	defer func() { result = result.publicContract() }()
	s.finishInputPhase(ctx, &r)
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return r, condition
	}
	if r.EndedAt != nil {
		return s.withValueApply(r), nil
	}
	if live, err := s.rpc(ctx, r.ID, "status"); err == nil {
		if live.StartedAt == nil && live.InputSnapshotID == r.InputSnapshotID {
			live.LaunchPhase = r.LaunchPhase
			live.Outage = r.Outage
		}
		return s.withValueApply(live), nil
	}
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return r, condition
	}
	lost, err := s.supervisorLost(ctx, r, true)
	if err != nil {
		return r, err
	}
	if lost {
		// Cleanup can be published after the original read and before the
		// controller closes its endpoint and releases the lease.
		current, err := s.readContext(ctx, r.ID)
		if err != nil {
			return r, err
		}
		r = current
		s.finishInputPhase(ctx, &r)
		if r.EndedAt != nil {
			return s.withValueApply(r), nil
		}
		r.State = "interrupted"
		r.Reason = "supervisor_lost"
		return s.withValueApply(r), nil
	}
	if r.StartedAt == nil {
		r.State = "starting"
		r.Reason = ""
		return s.withValueApply(r), nil
	}
	r.State = "unknown"
	r.Reason = "supervisor_unavailable"
	return s.withValueApply(r), nil
}

func (s Store) Status(ctx context.Context, id string) (Record, *protocol.Error) {
	r, err := s.readContext(ctx, id)
	if err != nil {
		return r, err
	}
	return s.statusRecord(ctx, r)
}

func (s Store) leaseFree(ctx context.Context, id string) bool {
	_, hasMarker, markerErr := s.readLaunchMarker(id)
	if markerErr != nil {
		return false
	}
	available, err := s.leaseAvailable(ctx, id, !hasMarker)
	return err == nil && available
}

func (s Store) storedRecords(ctx context.Context) ([]Record, *protocol.Error) {
	items := []Record{}
	if err := s.scanRecords(ctx, func(r Record) {
		items = append(items, r)
	}); err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
	return items, nil
}

func (s Store) scanRecords(ctx context.Context, visit func(Record)) *protocol.Error {
	entries, err := os.ReadDir(s.root())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return storageErrorAt("enumerate_execution_records", err)
	}
	holes, condition := scanRecordEntries(ctx, entries, func(id string) (storedExecution, *protocol.Error) {
		return s.inspectLocalContext(ctx, id)
	}, visit)
	if condition != nil {
		return condition
	}
	return s.verifyArchiveHoles(ctx, holes)
}

type recordInspector func(string) (storedExecution, *protocol.Error)

func scanRecordEntries(ctx context.Context, entries []os.DirEntry, inspect recordInspector, visit func(Record)) ([]string, *protocol.Error) {
	holes := []string{}
	for _, entry := range entries {
		id := entry.Name()
		if !validID(id) {
			continue
		}
		if err := protocol.ContextError(ctx.Err()); err != nil {
			return nil, err
		}
		stored, inspectErr := inspect(id)
		if inspectErr != nil {
			return nil, inspectErr
		}
		switch stored.State {
		case executionActive:
			visit(stored.Record)
		case executionMissing, executionArchived:
			continue
		case executionHole:
			holes = append(holes, id)
		default:
			return nil, invariantStorage("classify_execution")
		}
	}
	return holes, nil
}

func (s Store) verifyArchiveHoles(ctx context.Context, holes []string) *protocol.Error {
	if len(holes) > 0 {
		proofs, proofErr := s.legacyProofs(ctx, holes)
		if proofErr != nil {
			return proofErr
		}
		for _, id := range holes {
			if _, ok := proofs[id]; !ok {
				return corruptStorage("resolve_missing_execution_record")
			}
		}
	}
	return nil
}

func (s Store) List(ctx context.Context, profile string) ([]Record, *protocol.Error) {
	if profile != "" && !project.ValidProfile(profile) {
		return nil, failure("invalid_argument")
	}
	stored, err := s.storedRecords(ctx)
	if err != nil {
		return nil, err
	}
	items := []Record{}
	for _, r := range stored {
		if profile != "" && r.Profile != profile {
			continue
		}
		live, statusErr := s.statusRecord(ctx, r)
		if statusErr != nil {
			return nil, statusErr
		}
		if profile == "" || live.Profile == profile {
			items = append(items, live)
		}
	}
	return items, nil
}

// StoredRecords reads process records without contacting live supervisors.
func (s Store) StoredRecords(ctx context.Context) ([]Record, *protocol.Error) {
	return s.storedRecords(ctx)
}

// ProfileNames enumerates profiles from process metadata without opening retained
// bodies or contacting live supervisors. Catalog-style discovery stays passive.
func (s Store) ProfileNames(ctx context.Context) ([]string, *protocol.Error) {
	records, err := s.StoredMetadata(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, record := range records {
		names[record.Profile] = true
	}
	items := make([]string, 0, len(names))
	for name := range names {
		items = append(items, name)
	}
	sort.Strings(items)
	return items, nil
}
func (s Store) Active(ctx context.Context, instance string) *protocol.Error {
	items, e := s.StoredRecords(ctx)
	if e != nil {
		return e
	}
	for _, r := range items {
		if r.Instance != instance {
			continue
		}
		if r.EndedAt == nil {
			live, err := s.statusRecord(ctx, r)
			if err != nil {
				return err
			}
			r = live
		}
		if (r.EndedAt == nil && r.State != "interrupted") || !s.leaseFree(ctx, r.ID) {
			return failure("process_active")
		}
	}
	return nil
}
func (s Store) Lock(ctx context.Context) (func(), error) {
	return tasks.Lock(ctx, filepath.Join(s.root(), "operations.lock"))
}
func (s Store) Apply(ctx context.Context, q Request) (Result, *protocol.Error) {
	var out Result
	if q.AutoGoal != nil && (q.Action != "restart" || s.PrepareInput == nil && !q.ReplayOnly) {
		return out, failure("invalid_argument")
	}
	if !validID(q.RequestID) || q.Bundle != nil && (!project.ValidProfile(*q.Bundle) || (q.Action != "start" && q.Action != "restart")) {
		return out, failure("invalid_argument")
	}
	if q.Action == "start" && q.ID != "" || q.Action != "start" && (q.Command != "" || q.Directory != "") {
		return out, failure("invalid_argument")
	}
	// Store.Lock remains exclusive for maintenance and old clients. Independent
	// operations share that barrier and serialize only their request/resource.
	unlock, lockErr := s.lockOperations(ctx)
	if lockErr != nil {
		return out, lockErr
	}
	defer unlock()
	requestUnlock, bindingErr := s.lockExecutionRequest(ctx, q.RequestID)
	if bindingErr != nil {
		return out, bindingErr
	}
	defer requestUnlock()
	if binding, exists, condition := s.readExecutionBinding(q.RequestID); condition != nil {
		return out, condition
	} else if exists && (q.ID != binding.ID || executionSelectionSignature(q) != binding.Signature) {
		return out, failure("request_conflict")
	}
	b, _ := json.Marshal(q)
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(b))
	receiptPath := filepath.Join(s.root(), "receipts", q.RequestID+".json")
	var old receipt
	receiptExists := false
	if e := s.readReceiptContext(ctx, receiptPath, &old); e == nil {
		receiptExists = true
		if old.Fingerprint != fingerprint {
			return out, failure("request_conflict")
		}
		if old.Done {
			old.Result.Replayed = true
			return old.Result, launchResultFailure(q.Action, old.Result)
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return out, storageErrorAt("read_operation_receipt", e)
	}
	if q.ReplayOnly {
		return out, failure("process_pending")
	}
	identity, identityErr := s.operationIdentity(ctx, q)
	if identityErr != nil {
		return out, identityErr
	}
	resourceUnlock, lockErr := s.lockSingleton(ctx, identity)
	if lockErr != nil {
		return out, lockErr
	}
	defer resourceUnlock()
	q.lockIdentity = identity
	if cleanupErr := s.cleanupLaunchStagingContext(ctx); cleanupErr != nil {
		return out, cleanupErr
	}
	if !receiptExists {
		if err := writePrivateContext(ctx, receiptPath, receipt{Fingerprint: fingerprint}); err != nil {
			return out, storageErrorAt("prepare_operation_receipt", err)
		}
	}
	attempt, attemptErr := s.prepareAttempt(ctx, q)
	if attemptErr != nil {
		return out, attemptErr
	}
	attempt.State, attempt.Reason, attempt.EndedAt = "starting", "", nil
	if attemptErr := s.saveAttempt(attempt, Result{}, nil); attemptErr != nil {
		return out, attemptErr
	}
	var err *protocol.Error
	switch q.Action {
	case "start":
		out, err = s.start(ctx, q, "")
	case "stop", "restart":
		var r Record
		r, err = s.readContext(ctx, q.ID)
		if err != nil {
			break
		}
		if q.AutoGoal != nil {
			// A retry may observe a committed successor after the original has
			// stopped. Reconcile that exact execution; never create another.
			if candidate, e := s.readContext(ctx, q.RequestID); e == nil {
				if candidate.Previous != r.ID || candidate.InputVersion == nil || candidate.InputVersion.Identity != *q.AutoGoal {
					err = failure("request_conflict")
					break
				}
				out, err = s.start(ctx, q, r.ID)
				break
			} else if e.Code != "process_not_found" {
				err = e
				break
			}
			live, e := s.statusRecord(ctx, r)
			if e != nil || live.State != "running" || live.EndedAt != nil {
				err = failure("process_not_running")
				break
			}
			if len(recentAutoRestarts(r.AutoRestarts, time.Now())) >= AutoRestartLimit {
				err = failure("restart_storm")
				break
			}
			if r.AutoOrigin != "" {
				parent, e := s.parentValueApply(r)
				if e != nil || parent.State != "applied" || parent.NextID != r.ID {
					err = failure("previous_apply_incomplete")
					break
				}
			}
			p, e := profilekey.ResolveProject(s.Data, r.Directory, "")
			if e != nil || p.Profile != r.Profile || p.Root != r.Directory || p.Commands[r.Command].ValuesUpdate != "restart" {
				err = failure("values_update_disabled")
				break
			}
		}
		if q.Action == "stop" && (q.Env != nil || q.Capture != nil || q.Bundle != nil) {
			err = failure("invalid_argument")
			break
		}
		if q.Action == "restart" && q.Bundle == nil {
			q.Bundle = r.BundleOverride
		}
		if q.Action == "restart" && r.ProxyMode {
			q.ProxyMode = true
			if q.Network == nil {
				err = failure("network_snapshot_required")
				break
			}
		}
		if q.Action == "restart" && r.EndedAt == nil && q.RestartPreflight != nil {
			err = q.RestartPreflight(ctx, r, RestartBeforeStop)
			if err != nil {
				break
			}
		}

		if q.Action == "restart" && s.PrepareInput != nil {
			q.Directory = r.Directory
			q.Command = r.Command
			if q.Env == nil {
				q.Env = r.EnvOverride
			}
			if q.Capture == nil {
				q.Capture = &r.Capture
			}
			q.BeforeStart = nil
			q.stopPrevious = func(ctx context.Context) *protocol.Error {
				stopped, e := s.stop(ctx, r)
				out.Changed = out.Changed || stopped.Changed
				return e
			}
			started, e := s.start(ctx, q, r.ID)
			if started.Item.ID != "" {
				out.Item = started.Item
			}
			out.Changed = out.Changed || started.Changed
			err = e
			break
		}
		out, err = s.stop(ctx, r)
		if err != nil {
			break
		}
		if q.Action == "restart" {
			q.Directory = r.Directory
			q.Command = r.Command
			if q.Env == nil {
				q.Env = r.EnvOverride
			}
			if q.Capture == nil {
				q.Capture = &r.Capture
			}
			if q.RestartPreflight != nil {
				legacyBeforeStart := q.BeforeStart
				q.BeforeStart = func(ctx context.Context) *protocol.Error {
					if preflightErr := q.RestartPreflight(ctx, r, RestartBeforeStart); preflightErr != nil {
						return preflightErr
					}
					if legacyBeforeStart != nil {
						return legacyBeforeStart(ctx)
					}
					return nil
				}
			}
			started, startErr := s.start(ctx, q, r.ID)
			if started.Item.ID != "" {
				out.Item = started.Item
			}
			out.Changed = out.Changed || started.Changed
			err = startErr
		}
	default:
		err = failure("invalid_argument")
	}
	if out.Item.ID == "" && old.Result.Item.ID != "" {
		out.Item = old.Result.Item
	}
	out.Changed = out.Changed || old.Result.Changed
	out.Replayed = receiptExists
	stored := out
	stored.Replayed = false
	// The immutable result already contains the terminal launch outcome. Derive
	// its failure on both commit and replay, including receipts from old builds,
	// without changing the receipt format or ever launching a second child.
	launchErr := launchResultFailure(q.Action, out)
	if err == nil {
		err = launchErr
	}
	if attemptErr := s.saveAttempt(attempt, out, err); attemptErr != nil {
		return out, protocol.WithEffects(attemptErr, "unknown")
	}
	terminal := launchErr != nil && launchErr.Code != "launch_outcome_unknown" && err == launchErr
	finalize, cancelFinalize := context.WithTimeout(context.WithoutCancel(ctx), executionFinalizeTimeout)
	defer cancelFinalize()
	if err != nil && !terminal {
		if writeErr := writePrivateContext(finalize, receiptPath, receipt{Fingerprint: fingerprint, Result: stored}); writeErr != nil {
			if ctx.Err() != nil && errors.Is(writeErr, context.DeadlineExceeded) {
				return out, protocol.WithEffects(err, "unknown")
			}
			return out, protocol.WithEffects(storageErrorAt("save_pending_receipt", writeErr), "unknown")
		}
		out.Replayed = receiptExists
		return out, err
	}
	if writeErr := writePrivateContext(finalize, receiptPath, receipt{Fingerprint: fingerprint, Result: stored, Done: true}); writeErr != nil {
		return out, protocol.WithEffects(storageErrorAt("commit_operation_receipt", writeErr), "unknown")
	}
	out.Replayed = receiptExists
	return out, err
}

func launchResultFailure(action string, result Result) *protocol.Error {
	r := result.Item
	if action == "stop" || r.ID == "" || r.StartedAt != nil {
		return nil
	}
	code := ""
	if r.Reason == "launch_outcome_unknown" || r.State == "unknown" || r.State == "interrupted" {
		code = "launch_outcome_unknown"
	} else if r.Reason == "canceled_before_supervisor_start" && r.EndedAt != nil {
		code = "canceled"
	} else if r.Reason == "deadline_exceeded_before_supervisor_start" && r.EndedAt != nil {
		code = "deadline_exceeded"
	} else if r.State == "failed" && r.EndedAt != nil {
		code = "execution_failed"
	} else if r.State == "stopped" && r.EndedAt != nil {
		code = "process_not_running"
	}
	if code == "" {
		return nil
	}
	e := failure(code)
	if code != "launch_outcome_unknown" {
		e.Message = "The command did not start. This request is complete; retrying its UUID replays this failure."
	}
	target := map[string]any{"kind": "process", "name": r.ID, "id": r.ID}
	if r.Profile != "" {
		target["profile"] = r.Profile
	}
	if r.Directory != "" {
		target["directory"] = r.Directory
	}
	if r.Command != "" {
		target["command"] = r.Command
	}
	scope := protocol.InvocationContext{IsolatedRoot: r.IsolatedRoot}
	remedies := []protocol.Remedy{protocol.LocalAction([]string{"devtools", "process", "status", r.ID}, nil, "Inspect this execution before choosing a new operation.", "read").Remedy(scope)}
	if r.Capture {
		remedies = append(remedies, protocol.LocalAction([]string{"devtools", "process", "logs", r.ID}, nil, "Read retained output for this execution.", "read").Remedy(scope))
	}
	e.Details = map[string]any{
		"phase": "observe", "id": r.ID, "reason": r.Reason,
		"target": target, "remedies": remedies,
		"retry": "inspect_first", "effects": "committed",
		"facts": map[string]any{"state": r.State, "outage": r.Outage, "previous_id": r.Previous, "changed": result.Changed, "replayed": result.Replayed},
	}
	if code == "launch_outcome_unknown" {
		e.Details["effects"] = "unknown"
	} else if r.Outage {
		e.Details["effects"] = "partial"
	}
	return e
}
func (s Store) start(ctx context.Context, q Request, previous string) (result Result, condition *protocol.Error) {
	defer progress.Begin(ctx, "Starting execution and checking its controller")()
	var out Result
	// Request identity also names the execution, so retry after a lost receipt
	// observes the same run instead of launching another command.
	if r, e := s.readContext(ctx, q.RequestID); e == nil {
		s.finishInputPhase(ctx, &r)
		out.Item = r
		out.Changed = true
		if r.StartedAt == nil && r.EndedAt == nil {
			current, _, reconcileErr := s.terminalizeLost(ctx, r, true)
			out.Item = current
			if reconcileErr != nil {
				return out, reconcileErr
			}
			if current.EndedAt != nil {
				return out, nil
			}
			return out, failure("process_pending")
		}
		return out, nil
	} else if e.Code != "process_not_found" {
		return out, e
	}
	p, e := profilekey.ResolveProject(s.Data, q.Directory, "")
	if e != nil {
		return out, e
	}
	if q.lockIdentity != "" && singletonIdentity(p.Profile, p.Root, q.Command) != q.lockIdentity {
		return out, failure("instance_conflict")
	}
	c, ok := p.Commands[q.Command]
	if !ok {
		return out, failure("command_not_found")
	}
	selection := c.Bundle
	if selection == "" {
		selection = p.Bundle
	}
	if q.Bundle != nil {
		if !project.ValidProfile(*q.Bundle) {
			return out, failure("invalid_argument")
		}
		selection = *q.Bundle
	}
	if selection == "" {
		selection = "all"
	}
	env := c.Env
	if q.Env != nil {
		env = *q.Env
		if env != "" && !project.ValidProfile(env) {
			return out, failure("invalid_argument")
		}
	}
	capture := q.Capture != nil && *q.Capture
	if q.BeforeStart != nil {
		list, listErr := s.CommandCandidates(ctx, p.Profile, p.Root, q.Command)
		if listErr != nil {
			return out, listErr
		}
		for _, r := range list {
			if r.ID != previous && r.Directory == p.Root && r.Command == q.Command && r.EndedAt == nil && r.State != "interrupted" {
				if r.State == "unknown" {
					return out, failure("process_unavailable")
				}
				if r.Mode == "foreground" || r.ProxyMode != q.ProxyMode || !sameExecutionEnvironment(r, env, c.Inject || q.Env != nil, q.Env) || r.Capture != capture || !sameExecutionSelection(r, selection, q.Bundle) {
					return out, executionConflict(r)
				}
				return Result{Item: r}, nil
			}
		}
		if err := q.BeforeStart(ctx); err != nil {
			return out, err
		}
	}
	ps := ports.Store{Directory: filepath.Join(s.Data, "ports")}
	var instance ports.Instance
	e = ps.Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
		i := st.Find(p.Profile, "", p.Root)
		if i != nil {
			instance = *i
			return false, nil
		}
		i, e := st.Register(p.Profile, p.Root)
		if e != nil {
			return false, e
		}
		instance = *i
		return true, nil
	})
	if e != nil {
		return out, e
	}
	if q.BeforeStart == nil {
		list, listErr := s.CommandCandidates(ctx, p.Profile, p.Root, q.Command)
		if listErr != nil {
			return out, listErr
		}
		for _, r := range list {
			if r.ID != previous && r.Instance == instance.ID && r.Command == q.Command && r.EndedAt == nil && r.State != "interrupted" {
				if r.State == "unknown" {
					return out, failure("process_unavailable")
				}
				if r.Mode == "foreground" || r.ProxyMode != q.ProxyMode || !sameExecutionEnvironment(r, env, c.Inject || q.Env != nil, q.Env) || r.Capture != capture || !sameExecutionSelection(r, selection, q.Bundle) {
					return out, executionConflict(r)
				}
				return Result{Item: r}, nil
			}
		}
	}
	r := Record{ID: q.RequestID, Mode: "managed", Profile: p.Profile, Instance: instance.ID, Directory: p.Root, Command: q.Command, Env: env, EnvOverride: q.Env, Selection: selection, BundleOverride: q.Bundle, Capture: capture, CreatedAt: time.Now().UTC(), State: "starting", Previous: previous}
	r.Cleanup = initialCleanup()
	if q.AutoGoal != nil {
		parent, e := s.readContext(ctx, previous)
		if e != nil {
			return out, e
		}
		r.AutoOrigin = parent.ID
		r.AutoRestarts = append(recentAutoRestarts(parent.AutoRestarts, r.CreatedAt), r.CreatedAt)
	}
	r.ProxyMode = q.ProxyMode
	r.IsolatedRoot = s.IsolatedRoot
	if q.ProxyMode {
		if q.Network == nil || !validID(q.Network.ID) || q.Network.InstanceID != instance.ID {
			return out, failure("network_snapshot_required")
		}
		r.NetworkSnapshotID = q.Network.ID
	}
	inject := c.Inject || q.Env != nil
	r.Inject = &inject

	var prepared execution.Prepared
	if s.PrepareInput != nil {
		var e *protocol.Error
		prepared, e = s.PrepareInput(ctx, r, q.Network)
		if e != nil {
			return out, e
		}
		if prepared.Release != nil {
			defer prepared.Release()
		}
		if prepared.Input == nil {
			return out, failure("input_snapshot_unavailable")
		}
		delivery := prepared.Input.Metadata().Delivery
		if q.AutoGoal != nil && (delivery == nil || delivery.Identity != *q.AutoGoal) {
			return out, failure("value_goal_changed")
		}
		r.InputVersion = delivery.Clone()
		r.Selection = prepared.Input.Metadata().Selection
		outputPlan := prepared.Input.Metadata().Output
		r.Output = &outputPlan
		r.InputSnapshotID = prepared.Input.Metadata().InputID
		r.LaunchPhase = "prepared"
	}
	exe, err := os.Executable()
	if err != nil {
		return out, storageErrorAt("resolve_executable", err)
	}
	lease, launchErr := s.prepareLaunchContext(ctx, r, q.Network)
	if launchErr != nil {
		return out, protocol.WithEffects(launchErr, "unknown")
	}
	// The execution record is durable before the launcher can bind its input.
	defer func() { protocol.WithEffects(condition, "partial") }()
	entry := "__process-serve"
	if s.PrepareInput != nil {
		entry = "__process-launch"
	}
	cmd := exec.Command(exe, entry, s.Data, r.ID, "3")
	var channel *launcherInputChannel
	if s.PrepareInput != nil {
		var err error
		channel, err = newLauncherInputChannel(ctx, cmd)
		if err != nil {
			if condition := protocol.ContextError(ctx.Err()); condition != nil {
				return s.finishUnspawned(ctx, lease, r, condition.Code+"_before_supervisor_start")
			}
			lease.unlockClose()
			return out, storageErrorAt("create_launcher_channel", err)
		}
		defer channel.close()
	}
	cmd.Env, _ = process.SelectParent(os.Environ(), process.ParentPolicy{})
	if r.IsolatedRoot != "" {
		cmd.Env = append(cmd.Env, "DEVTOOLS_ISOLATED_ROOT="+r.IsolatedRoot)
	}
	cmd.Dir = p.Root

	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return s.finishUnspawned(ctx, lease, r, condition.Code+"_before_supervisor_start")
	}
	if err = startSupervisor(cmd, lease.file); err != nil {
		return s.finishUnspawned(ctx, lease, r, "supervisor_start_failed")
	}
	_ = lease.closeReference()
	supervisorDone := make(chan struct{})
	go func() { defer close(supervisorDone); _ = cmd.Wait() }()
	committed := false
	if channel != nil {
		defer func() {
			channel.close()
			if !committed {
				select {
				case <-supervisorDone:
				case <-time.After(2 * time.Second):
				}
			}
		}()
	}

	if channel != nil {
		channel.inherited()
		_, handoffErr := channel.bind(prepared.Input)
		if handoffErr == nil {
			handoffErr = channel.admit()
		}
		if handoffErr != nil {
			if handoffErr.Details != nil {
				handoffErr.Details["profile"] = r.Profile
				handoffErr.Details = protocol.BindGuidance(handoffErr.Details, protocol.InvocationContext{IsolatedRoot: r.IsolatedRoot, Profile: r.Profile, ProfileKnown: true}).(map[string]any)
			}
			return Result{Item: r}, handoffErr
		}
		r.LaunchPhase = "admitted"
		if err := writePrivateContext(ctx, s.path(r.ID, "record.json"), r); err != nil {
			return Result{Item: r}, storageErrorAt("write_execution_record", err)
		}
		changed := false
		if q.stopPrevious != nil {
			if e := q.stopPrevious(ctx); e != nil {
				return Result{Item: r}, e
			}
			changed = true
		}
		r.LaunchPhase = "committed"
		if err := writePrivateContext(ctx, s.path(r.ID, "record.json"), r); err != nil {
			condition := storageErrorAt("write_execution_record", err)
			if changed {
				condition = protocol.WithEffects(condition, "partial")
			}
			return Result{Item: r, Changed: changed}, condition
		}
		if condition := protocol.ContextError(ctx.Err()); condition != nil {
			if changed {
				condition = protocol.WithEffects(condition, "partial")
			}
			return Result{Item: r, Changed: changed}, condition
		}
		if e := channel.commit(); e != nil {
			return Result{Item: r, Changed: changed}, e
		}
		committed = true
	}
	wait, cancel := context.WithTimeout(ctx, legacyStartupGrace)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-wait.Done():
			return Result{Item: r, Changed: true}, protocol.WithEffects(failure("process_pending"), "unknown")
		case <-tick.C:
			current, e := s.readContext(wait, r.ID)
			if wait.Err() != nil {
				return Result{Item: r, Changed: true}, protocol.WithEffects(failure("process_pending"), "unknown")
			}
			if e != nil {
				return out, e
			}
			if current.StartedAt != nil || current.EndedAt != nil {
				return Result{Item: current, Changed: true}, nil
			}
		}
	}
}

// The caller still owns the lease and knows no supervisor was started.
func (s Store) finishUnspawned(ctx context.Context, lease *lockedLease, r Record, reason string) (Result, *protocol.Error) {
	finalize, cancel := context.WithTimeout(context.WithoutCancel(ctx), executionFinalizeTimeout)
	defer cancel()
	now := time.Now().UTC()
	r.EndedAt, r.State, r.Reason = &now, "failed", reason
	r.Cleanup = CleanupStatus{Scope: ownedScope(), State: "complete", Reason: "owned_scope_released"}
	writeErr := writePrivateContext(finalize, s.path(r.ID, "record.json"), r)
	leaseErr := lease.unlockClose()
	if err := errors.Join(writeErr, leaseErr); err != nil {
		return Result{Item: r, Changed: true}, protocol.WithEffects(storageErrorAt("finalize_launch", err), "unknown")
	}
	return Result{Item: r, Changed: true}, nil
}

func sameExecutionSelection(record Record, selected string, override *string) bool {
	if (record.BundleOverride == nil) != (override == nil) {
		return false
	}
	if override != nil && *override != *record.BundleOverride {
		return false
	}
	previous := record.Selection
	if previous == "" {
		previous = "all"
	}
	return previous == selected
}

func sameExecutionEnvironment(record Record, env string, inject bool, override *string) bool {
	if record.Env != env {
		return false
	}
	if record.Inject != nil {
		return *record.Inject == inject
	}
	// Older records have no injection snapshot. Preserve reuse for the same
	// selection, but do not guess equivalence when explicit selection changes.
	return (record.EnvOverride != nil) == (override != nil)
}
func (s Store) stoppedResult(ctx context.Context, r Record, changed bool) (Result, *protocol.Error) {
	out := Result{Item: r, Changed: changed}
	if unverifiedOwnedCleanup(r) {
		return out, cleanupUnknown(r)
	}
	if r.Cleanup.State == "complete" && !s.leaseFree(ctx, r.ID) {
		return out, failure("process_pending")
	}
	return out, nil
}

func (s Store) stop(ctx context.Context, r Record) (Result, *protocol.Error) {
	defer progress.Begin(ctx, "Stopping execution and verifying cleanup")()
	if r.EndedAt != nil {
		if unverifiedOwnedCleanup(r) {
			if result, failure, handled := s.recoverLostExecution(ctx, r, nil); handled {
				return result, failure
			}
		}
		return s.stoppedResult(ctx, r, false)
	}
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return Result{}, condition
	}
	if _, e := s.rpc(ctx, r.ID, "stop"); e != nil {
		if ctx.Err() != nil {
			return Result{Item: r}, protocol.WithEffects(failure("process_pending"), "unknown")
		}
		if result, failure, handled := s.recoverLostExecution(ctx, r, nil); handled {
			return result, failure
		}
		current, changed, reconcileErr := s.terminalizeLost(ctx, r, false)
		if reconcileErr != nil {
			return Result{}, reconcileErr
		}
		if changed || current.EndedAt != nil {
			// r was active when this stop began. A terminal record observed
			// after a lost reply is still a known transition, even when the
			// supervisor persisted it before reconciliation read it.
			return s.stoppedResult(ctx, current, true)
		}
		// A lost RPC reply does not prove the controller rejected stop. Keep
		// uncertainty while its lease is held; never report no effects here.
		r.State, r.Reason = "unknown", "stop_outcome_unknown"
		r.Cleanup.State, r.Cleanup.Reason = "unknown", "stop_outcome_unknown"
		return Result{Item: r}, cleanupUnknown(r)
	}
	wait, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-wait.Done():
			return Result{Item: r, Changed: true}, protocol.WithEffects(failure("process_pending"), "unknown")
		case <-tick.C:
			current, e := s.readContext(wait, r.ID)
			if wait.Err() != nil {
				return Result{Item: r, Changed: true}, protocol.WithEffects(failure("process_pending"), "unknown")
			}
			if e != nil {
				return Result{}, e
			}
			if current.EndedAt != nil && s.leaseFree(ctx, r.ID) {
				return s.stoppedResult(ctx, current, true)
			}
		}
	}
}
func (s Store) Logs(ctx context.Context, id string) (string, *protocol.Error) {
	r, e := s.Status(ctx, id)
	if e != nil {
		return "", e
	}
	if !r.Capture {
		return "", failure("logs_disabled")
	}
	if r.EndedAt != nil && time.Since(*r.EndedAt) > retention.RawProcessLogAge {
		return "", failure("logs_expired")
	}
	b, exists, logErr := s.LogSnapshot(ctx, id)
	if logErr != nil {
		return "", logErr
	}
	if !exists {
		return "", nil
	}
	return string(bytes.ToValidUTF8(b, []byte("�"))), nil
}
