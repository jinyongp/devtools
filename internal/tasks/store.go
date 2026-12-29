package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/jinyongp/devtools/internal/idref"
	"github.com/jinyongp/devtools/internal/location"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/storageerr"
	"github.com/jinyongp/devtools/internal/storageupgrade"
)

type Receipt struct {
	Fingerprint string `json:"fingerprint"`
	ContextHash string `json:"context_hash"`
	Result      Object `json:"result"`
}
type Journal struct {
	Version  int                `json:"version"`
	Profile  string             `json:"profile"`
	Events   []Event            `json:"events"`
	Receipts map[string]Receipt `json:"receipts"`
	Contexts map[string]string  `json:"contexts"`
}
type Store struct {
	Directory          string
	Profile            string
	Cache              string
	queryCacheExplicit bool
	// Test seam around the active-v3 WAL fsync commit point.
	commitV3 func(func() error) error
	// Test seam between a lockless completion read and its stability recheck.
	completionHook func()
}

func (s Store) path() string {
	return profilekey.CanonicalPath(s.Directory, s.Profile)
}
func storageError(causes ...error) *protocol.Error {
	var cause error
	if len(causes) != 0 {
		cause = causes[0]
	}
	return storageErrorAt("access_storage", "task_store", cause)
}

func storageErrorAt(operation, resource string, cause error) *protocol.Error {
	return protocol.WithStorageDetails(protocol.NewError("storage_error", "Cannot access private task storage.", 1, nil), "tasks", operation, resource, cause)
}

func corruptStorage(operation, resource string) *protocol.Error {
	return storageErrorAt(operation, resource, storageerr.ErrCorrupt)
}

func gateError(ctx context.Context, cause error) *protocol.Error {
	if e := protocol.ContextError(ctx.Err()); e != nil {
		return e
	}
	return storageErrorAt("acquire_lock", "task_store", cause)
}

func ReadPrivate(path string, v any) error {
	f, e := platformfs.OpenPrivate(path, os.O_RDONLY, 0)
	if e != nil {
		return e
	}
	defer f.Close()
	if platformfs.CheckFile(f.File) != nil {
		return errors.New("private file required")
	}
	return DecodeDocument(f, v)
}

// DecodeDocument decodes one strict document after the caller has checked
// access to the storage object.
func DecodeDocument(reader io.Reader, v any) error {
	d := json.NewDecoder(reader)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return storageerr.Decode("decode_document", "private_document", e)
	}
	if e := d.Decode(new(any)); e != io.EOF {
		return storageerr.Wrap("decode_document", "private_document", "invalid_storage", errors.New("expected one stored document"))
	}
	return nil
}

func Lock(ctx context.Context, path string) (func(), error) {
	return maintenance.LockExclusive(ctx, path)
}

func LockShared(ctx context.Context, path string) (func(), error) {
	return maintenance.LockShared(ctx, path)
}

func LockExclusive(ctx context.Context, path string) (func(), error) {
	return maintenance.LockExclusive(ctx, path)
}

func (s Store) emptyJournal() *Journal {
	return &Journal{Version: 1, Profile: s.Profile, Events: []Event{}, Receipts: map[string]Receipt{}, Contexts: map[string]string{}}
}

func (s Store) loadResolved() (*Journal, *State, taskStorageInfo, *protocol.Error) {
	info, resolveErr := s.resolveStorage()
	if resolveErr != nil {
		return nil, nil, info, resolveErr
	}
	if info.V3 != nil {
		journal, state, err := s.loadV3(*info.V3)
		return journal, state, info, err
	}
	switch info.Profile.Mode {
	case profilekey.ModeNone:
		journal := s.emptyJournal()
		state, err := replayJournal(journal)
		return journal, state, info, err
	case profilekey.ModeLegacy, profilekey.ModeCanonical:
		return nil, nil, info, storageupgrade.Required("tasks")
	default:
		return nil, nil, info, corruptStorage("resolve_profile", "task_store")
	}
}

func (s Store) load() (*Journal, *State, *protocol.Error) {
	journal, state, _, err := s.loadResolved()
	return journal, state, err
}
func safeApply(s *State, e Event) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("invalid journal")
		}
	}()
	s.Apply(e)
	return nil
}
func (s Store) Read(ctx context.Context) (*State, *protocol.Error) {
	return s.readState(ctx, true, maintenance.ProfileRead)
}

// ReadHeld requires the caller to hold the data-root maintenance gate and adds
// the profile shared lock needed by correctness-bearing task reads.
func (s Store) ReadHeld(ctx context.Context) (*State, *protocol.Error) {
	if ctx.Err() != nil {
		return nil, protocol.ContextError(ctx.Err())
	}
	release, e := LockShared(ctx, s.path()+".lock")
	if e != nil {
		return nil, gateError(ctx, e)
	}
	defer release()
	return s.loadHistory()
}

func (s Store) ReadCurrent(ctx context.Context) (*State, *protocol.Error) {
	return s.readState(ctx, false, maintenance.ProfileQuery)
}

// ReadCurrentHeld requires the caller to hold the data-root maintenance gate.
// It validates the active physical storage under the profile shared lock but
// materializes only compact current state plus the bounded WAL tail.
func (s Store) ReadCurrentHeld(ctx context.Context) (*State, *protocol.Error) {
	if ctx.Err() != nil {
		return nil, protocol.ContextError(ctx.Err())
	}
	release, e := maintenance.LockQueryShared(ctx, s.path()+".lock")
	if e != nil {
		return nil, s.queryGateError(ctx, e)
	}
	defer release()
	return s.loadCurrent()
}

// CompletionIDs reads a stable best-effort snapshot without maintenance or
// profile locks. V3 head changes retry once instead of exposing a torn view.
func (s Store) CompletionIDs(kind, workstream string) ([]string, *protocol.Error) {
	return s.CompletionIDsFor(kind, workstream, CompletionFilter{})
}

func (s Store) CompletionIDsFor(kind, workstream string, filter CompletionFilter) ([]string, *protocol.Error) {
	state, e := s.completionState()
	if e != nil {
		return nil, e
	}
	ctx := context.Background()
	if workstream != "" && !validID(workstream) {
		workstream, e = state.resolveReference(ctx, "workstream", workstream)
		if e != nil {
			return nil, e
		}
	}
	if def := Find(filter.Action); def != nil && filter.Target != "" && !validID(filter.Target) {
		filter.Target, e = state.resolveReference(ctx, def.Kind, filter.Target)
		if e != nil {
			return nil, e
		}
	}
	if filter.Owner != "" && !validID(filter.Owner) {
		filter.Owner, e = state.resolveReference(ctx, "task", filter.Owner)
		if e != nil {
			return nil, e
		}
	}
	return state.completionIDs(kind, workstream, filter), nil
}
func (s Store) Profiles(ctx context.Context) ([]string, *protocol.Error) {
	release, gateErr := maintenance.AcquireShared(ctx, maintenance.Root(s.Directory))
	if gateErr != nil {
		return nil, gateError(ctx, gateErr)
	}
	defer release()
	items, err := profilekey.Enumerate(s.Directory, "tasks")
	if err != nil {
		return nil, storageErrorAt("enumerate_profiles", "task_store", err)
	}
	return items, nil
}

type Request struct {
	Action             string
	Target             string
	Body               Object
	Options            map[string]string
	CLIReferenceFields bool
	allocations        map[int]string
}

// Negative positions are for a command's single generated identity. Edit
// operations use their zero-based indices, stable across preparation attempts.
func (r Request) allocate(position int) string {
	if r.allocations == nil {
		return ID()
	}
	if r.allocations[position] == "" {
		r.allocations[position] = ID()
	}
	return r.allocations[position]
}

func (s Store) Execute(ctx context.Context, r Request) (Object, *protocol.Error) {
	if _, e := protocol.ParseEditCondition(r.Options["if-revision"], r.Options["if-match"]); e != nil {
		return nil, e
	}
	r.allocations = map[int]string{}
	return s.execute(ctx, r, false)
}

func (s Store) execute(ctx context.Context, r Request, exclusive bool) (Object, *protocol.Error) {
	def := Find(r.Action)
	if def == nil {
		return nil, failure("invalid_argument", "Unknown task action.")
	}
	if r.Options["if-match"] != "" && !def.SupportsEditCondition() {
		return nil, failure("invalid_argument", "This action does not accept --if-match.")
	}
	if def.Target && r.Target == "" {
		return nil, failure("invalid_argument", "Provide a target UUID.")
	}
	if r.Target != "" && !idref.UUID.Valid(r.Target) {
		return nil, failure("invalid_argument", "Invalid target UUID.")
	}
	if (r.Action == "run.claimed" || r.Action == "run.taken_over") && r.Options["dir"] != "" {
		directory, err := location.Canonical(r.Options["dir"])
		if err != nil {
			return nil, failure("invalid_argument", "Cannot resolve directory.")
		}
		options := make(map[string]string, len(r.Options))
		for key, value := range r.Options {
			options[key] = value
		}
		options["dir"] = directory
		r.Options = options
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if marshalErr := encoder.Encode(r.Body); marshalErr != nil {
		return nil, failure("invalid_argument", "Invalid request body.")
	}
	b := bytes.TrimSuffix(encoded.Bytes(), []byte("\n"))
	if r.Body == nil {
		b = []byte("{}")
	}
	body, bodyErr := decodeObject(string(b), 0)
	if bodyErr != nil {
		return nil, bodyErr
	}
	r.Body = body
	abbreviated := r.hasAbbreviatedReferences(def)
	if !abbreviated {
		if e := validateBody(def, body); e != nil {
			return nil, inputGuidance(r, e)
		}
	}
	preview := r.Action == "workstream.edited" && r.Options["dry-run"] == "true"
	if preview {
		c, _ := protocol.ParseEditCondition("", r.Options["if-match"])
		state, e := s.readSince(ctx, false, maintenance.ProfileQuery, c.Position)
		if e != nil {
			return nil, e
		}
		if abbreviated {
			if e := state.resolveRequestReferences(ctx, def, &r); e != nil {
				return nil, e
			}
		}
		if c.Match != "" {
			if e := state.checkEdit(r); e != nil {
				return nil, state.explain(r, e, s.Profile)
			}
		} else if r.Options["if-revision"] != fmt.Sprint(state.Revision) {
			return nil, state.explain(r, failure("revision_conflict", "Profile changed; read the latest revision."), s.Profile)
		}
		evaluation, e := EvaluateEdit(state, r.Target, r.Body, nil)
		if e != nil {
			return nil, state.explain(r, e, s.Profile)
		}
		out := evaluation.Result
		// Bind to the point actually shown, even if the edit token supplied
		// to open the preview was older.
		current := *state
		current.edits = nil
		out["apply_token"] = current.previewToken(r, state.Revision, out)
		delete(out, "target_id")
		out["profile"] = s.Profile
		out["previous_revision"] = state.Revision
		out["revision"] = state.Revision
		out["current_revision"] = state.Revision
		out["changed"] = false
		out["affected_ids"] = []string{}
		out["affected_count"] = 0
		out["action_ids"] = []string{}
		out["request_id"] = r.Options["request-id"]
		out["replayed"] = false
		if err := protocol.ContextError(ctx.Err()); err != nil {
			return nil, err
		}
		return out, nil
	}
	if !validID(r.Options["request-id"]) {
		return nil, failure("invalid_argument", "Provide a UUID request-id.")
	}
	access := maintenance.ProfileWrite
	var candidate *preparedWrite
	if exclusive {
		access = maintenance.ProfileMaintenance
	} else {
		candidate = s.prepareWrite(ctx, r)
	}
	return s.publish(ctx, r, def, abbreviated, access, candidate, 0)
}

func (s Store) publish(ctx context.Context, r Request, def *Definition, abbreviated bool, access maintenance.ProfileAccess, candidate *preparedWrite, retries int) (Object, *protocol.Error) {
	releaseGate, gateErr := maintenance.AcquireProfile(ctx, maintenance.Root(s.Directory), s.path()+".lock", access)
	if gateErr != nil {
		return nil, s.queryGateError(ctx, gateErr)
	}
	defer func() {
		if releaseGate != nil {
			releaseGate()
		}
	}()
	if failure := profilekey.CheckStorageAddress(ctx, maintenance.Root(s.Directory), s.Profile); failure != nil {
		return nil, failure
	}
	if orphanErr := s.CollectOrphanGenerationsHeld(); orphanErr != nil {
		return nil, storageErrorAt("collect_orphans", "task_store", orphanErr)
	}
	probed, probeErr := s.resolveStorage()
	if probeErr != nil {
		return nil, probeErr
	}
	var snapshot materializedState
	var snapshotState *State
	var snapshotErr error
	if valid, changed := candidate.refresh(ctx, probed); !valid {
		candidate = nil
	} else if changed && retries < 2 {
		releaseGate()
		releaseGate = nil
		finish := progress.Measure(ctx, "task.reprepare")
		candidate = prepareOn(ctx, r, candidate.base)
		finish()
		return s.publish(ctx, r, def, abbreviated, access, candidate, retries+1)
	}
	if probed.V3 != nil && candidate == nil {
		// One validated snapshot belongs to this exclusive-lock transaction.
		// Pending recovery updates coordination files and the WAL; apply its
		// recovered tail to this snapshot afterward instead of decoding it again.
		snapshot, snapshotState, snapshotErr = readMaterializedSnapshot(probed.V3.Snapshot, s.Profile)
		startOffset := int64(0)
		if snapshotErr == nil {
			startOffset = snapshot.WALOffset
		}
		if prepareErr := prepareWALForMutationAtOffset(*probed.V3, startOffset); prepareErr != nil {
			return nil, storageErrorAt("prepare_wal", "task_wal", prepareErr)
		}
		if recoverErr := recoverPendingV3AtOffset(*probed.V3, startOffset); recoverErr != nil {
			return nil, storageErrorAt("recover_pending", "task_wal", recoverErr)
		}
	}
	var (
		j       *Journal
		state   *State
		storage taskStorageInfo
		err     *protocol.Error
	)
	if candidate != nil {
		if e := cleanupPendingOrphans(*probed.V3, ""); e != nil {
			return nil, storageErrorAt("recover_pending", "task_wal", e)
		}
		storage, state = probed, candidate.base
		state.observation.verified = true
	} else if probed.V3 != nil {
		storage = probed
		current, needsCheckpoint, currentErr := loadMutationV3Snapshot(*probed.V3, snapshot, snapshotState, snapshotErr)
		if currentErr != nil {
			return nil, storageErrorAt("load_current", "task_wal", currentErr)
		}
		if needsCheckpoint {
			if checkpointErr := checkpointV3(*probed.V3, current); checkpointErr != nil {
				return nil, storageErrorAt("checkpoint", "task_store", checkpointErr)
			}
		}
		state = current
	} else {
		j, state, storage, err = s.loadResolved()
		if err != nil {
			return nil, err
		}
		if access != maintenance.ProfileMaintenance {
			releaseGate()
			releaseGate = nil
			return s.execute(ctx, r, true)
		}
	}
	// Preserve the spelling of CLI selectors in the request digest. The WAL
	// result and events contain canonical IDs, so replay never resolves again.
	fingerprint := hash(Object{"action": r.Action, "target": r.Target, "body": r.Body, "options": fingerprintOptions(r.Options)})
	var v3Receipt receiptCoordination
	var v3ReceiptExists bool
	if storage.V3 != nil {
		var readErr error
		v3Receipt, v3ReceiptExists, readErr = readCommittedReceipt(*storage.V3, r.Options["request-id"])
		if readErr != nil {
			return nil, storageErrorAt("read_receipt", "task_receipt", readErr)
		}
	}
	contextUsed := state.usesContext(r)
	if abbreviated {
		var legacyReceipt Receipt
		var legacyReceiptExists bool
		if j != nil {
			legacyReceipt, legacyReceiptExists = j.Receipts[r.Options["request-id"]]
		}
		if v3ReceiptExists {
			contextUsed = v3Receipt.ContextHash != ""
		} else if legacyReceiptExists {
			contextUsed = legacyReceipt.ContextHash != ""
		} else {
			if e := state.resolveRequestReferences(ctx, def, &r); e != nil {
				return nil, e
			}
			contextUsed = state.usesContext(r)
		}
	}
	if !contextUsed {
		options := map[string]string{}
		for key, value := range r.Options {
			if key != "context" {
				options[key] = value
			}
		}
		r.Options = options
	}
	token := r.Options["context"]
	var contextLookup ContextLookup
	contextRunID := ""
	if storage.V3 != nil {
		if contextUsed && token != "" {
			contextHash := hash(token)
			payload, exists, readErr := readCommittedContext(*storage.V3, contextHash)
			if readErr != nil {
				return nil, storageErrorAt("read_context", "task_context", readErr)
			}
			if exists {
				contextRunID = payload.RunID
				contextLookup = func(value string) (string, bool) {
					if value != contextHash {
						return "", false
					}
					return payload.RunID, true
				}
			}
		}
		if old := v3Receipt; v3ReceiptExists {
			if old.Fingerprint != fingerprint || contextUsed && old.ContextHash != hash(token) {
				return nil, failure("request_conflict", "This request ID was used with different input.")
			}
			result := copyObject(old.Result)
			if result["changed"] == false && result["claimed"] != false {
				return nil, state.noChangeFailure(r, s.Profile)
			}
			result["replayed"] = true
			result["current_revision"] = state.Revision
			if contextUsed {
				current := state.Runs[contextRunID]
				valid := current != nil && current.State == "running"
				result["context_valid"] = valid
				if !valid {
					if _, exists := result["context"]; exists {
						result["context"] = nil
					}
				}
			} else if run, ok := result["run"].(map[string]any); ok {
				current := state.Runs[str(run, "id")]
				valid := current != nil && current.State == "running"
				result["context_valid"] = valid
				if !valid {
					result["context"] = nil
				}
			}
			return result, nil
		}
	} else {
		contextLookup = mapContextLookup(j.Contexts)
		if old, ok := j.Receipts[r.Options["request-id"]]; ok {
			if old.Fingerprint != fingerprint || contextUsed && old.ContextHash != hash(token) {
				return nil, failure("request_conflict", "This request ID was used with different input.")
			}
			result := copyObject(old.Result)
			if result["changed"] == false && result["claimed"] != false {
				return nil, state.noChangeFailure(r, s.Profile)
			}
			result, err = normalizeReceipt(result, state)
			if err != nil {
				return nil, err
			}
			result["replayed"] = true
			result["current_revision"] = state.Revision
			if contextUsed {
				current := state.Runs[j.Contexts[hash(token)]]
				valid := current != nil && current.State == "running"
				result["context_valid"] = valid
				if !valid {
					if _, exists := result["context"]; exists {
						result["context"] = nil
					}
				}
			} else if run, ok := result["run"].(map[string]any); ok {
				current := state.Runs[str(run, "id")]
				valid := current != nil && current.State == "running"
				result["context_valid"] = valid
				if !valid {
					result["context"] = nil
				}
			}
			return result, nil
		}
	}
	if match := r.Options["if-match"]; match != "" && state.observation == nil && storage.V3 != nil {
		c, _ := protocol.ParseEditCondition("", match)
		if c.Position > 0 && c.Position < state.Revision {
			full := NewState()
			full.edits = &editWindow{from: c.Position, compareBasis: compareBasis(r.Action)}
			scan, scanErr := scanWAL(storage.V3.WAL, 0, true)
			if scanErr != nil {
				return nil, storageErrorAt("load_history", "task_wal", scanErr)
			}
			if _, _, readErr := applyReadFrames(ctx, *storage.V3, full, scan.Frames, 0, readFrameReceipt); readErr != nil {
				return nil, storageErrorAt("load_history", "task_wal", readErr)
			}
			state.edits = full.edits
		}
		state.observation = &readPoint{store: s, info: storage}
	}
	prepared := state
	if state.Version == 1 {
		prepared = state.clone()
		prepared.applyUpgrade(state.upgradeEvent())
		prepared.observation, prepared.edits = state.observation, state.edits
	}
	var events []Event
	var result Object
	var credential string
	if candidate != nil && candidate.ready && candidate.run == contextRunID {
		events, result, credential, err = candidate.events, candidate.result, candidate.credential, candidate.condition
	} else {
		var finish func()
		if candidate != nil {
			finish = progress.Measure(ctx, "task.reprepare")
		}
		events, result, credential, err = prepared.prepare(r, contextLookup)
		if finish != nil {
			finish()
		}
	}
	if err != nil {
		return nil, prepared.explain(r, err, s.Profile)
	}
	if len(events) == 0 && !(r.Action == "run.claimed" && result["claimed"] == false) {
		return nil, prepared.noChangeFailure(r, s.Profile)
	}
	if ctx.Err() != nil {
		return nil, protocol.ContextError(ctx.Err())
	}
	previousRevision := state.Revision
	before := state.beforeAppend(events)
	ids := []string{}
	committedEvents := make([]Event, 0, len(events)+1)
	if len(events) > 0 && state.Version == 1 {
		events = append([]Event{state.upgradeEvent()}, events...)
		if j != nil {
			j.Version = JournalVersion
		}
	}
	for _, e := range events {
		e.ID = ID()
		e.Sequence = state.Revision + 1
		e.RequestID = r.Options["request-id"]
		e.At = stamp()
		b, _ := json.Marshal(e)
		_ = json.Unmarshal(b, &e)
		state.Apply(e)
		if j != nil {
			j.Events = append(j.Events, e)
		}
		committedEvents = append(committedEvents, e)
		ids = append(ids, e.ID)
		for _, key := range []string{"basis_id", "record_id"} {
			if id := str(e.Data, key); id != "" {
				result[key] = id
			}
		}
	}
	newContexts := map[string]string{}
	triggerContextHash := ""
	if credential != "" {
		run := state.Current(str(result, "target_id"))
		triggerContextHash = hash(credential)
		if j != nil {
			j.Contexts[triggerContextHash] = run.ID
		}
		newContexts[triggerContextHash] = run.ID
		result["run"] = run
		result["context"] = credential
		result["context_valid"] = true
	}
	if contextUsed {
		result["context_valid"] = r.Action != "run.released" && r.Action != "task.completed"
	}
	if id := str(result, "target_id"); id != "" {
		if i := state.Items[id]; i != nil {
			result["item"] = state.View(i)
		}
	}
	delete(result, "target_id")
	result["profile"] = s.Profile
	result["previous_revision"] = previousRevision
	result["revision"] = state.Revision
	result["current_revision"] = state.Revision
	result["request_id"] = r.Options["request-id"]
	result["replayed"] = false
	result["changed"] = len(events) > 0
	result["action_ids"] = ids
	affected := changedItemIDs(before, state)
	if len(events) > 0 && len(affected) == 0 {
		return nil, before.noChangeFailure(r, s.Profile)
	}
	result["affected_ids"] = affected
	result["affected_count"] = len(affected)
	if r.Action == "workstream.edited" {
		raw, _ := json.Marshal(result)
		if len(raw) > 2<<20 {
			return nil, failure("invalid_argument", "Edit result exceeds 2 MiB; split the request.")
		}
	}
	contextHash := ""
	if contextUsed {
		contextHash = hash(token)
	}
	if j != nil {
		j.Receipts[r.Options["request-id"]] = Receipt{Fingerprint: fingerprint, ContextHash: contextHash, Result: result}
	}
	if err := protocol.ContextError(ctx.Err()); err != nil {
		return nil, err
	}
	// The durable write owns its outcome from here. Cancellation cannot
	// turn a committed or indeterminate result into a pre-commit failure.
	endPublish := progress.Measure(ctx, "task.publish")
	if storage.V3 != nil {
		err := commitActiveV3(*storage.V3, state, committedEvents, previousRevision, r.Options["request-id"], fingerprint, contextHash, result, newContexts, s.commitV3)
		endPublish()
		if err != nil {
			return nil, storageErrorAt("commit_wal", "task_wal", err)
		}
		if p := state.observation; p != nil && p.checkpointDue {
			releaseGate()
			releaseGate = nil
			s.checkpointAfterAppend(ctx, state, p)
		}
		return result, nil
	}
	defer endPublish()
	if err := s.migrateToV3(j, state, storage, previousRevision, r.Options["request-id"], triggerContextHash); err != nil {
		return nil, storageErrorAt("migrate_storage", "task_store", err)
	}
	return result, nil
}

func changedItemIDs(before, after *State) []string {
	seen := map[string]bool{}
	for id := range before.Items {
		seen[id] = true
	}
	for id := range after.Items {
		seen[id] = true
	}
	ids := []string{}
	for id := range seen {
		if before.Items[id] != after.Items[id] && !sameJSON(before.Items[id], after.Items[id]) ||
			before.Tracking[id] != after.Tracking[id] && !sameJSON(before.Tracking[id], after.Tracking[id]) {
			ids = append(ids, id)
		}
	}
	return unique(ids)
}

func normalizeReceipt(result Object, state *State) (Object, *protocol.Error) {
	applied := num(result, "revision")
	if _, ok := result["previous_revision"]; !ok {
		result["previous_revision"] = applied - len(arr(result, "action_ids"))
	}
	if _, ok := result["affected_ids"]; !ok {
		before, e := snapshotAt(state, num(result, "previous_revision"))
		if e != nil {
			return nil, e
		}
		after, e := snapshotAt(state, applied)
		if e != nil {
			return nil, e
		}
		affected := changedItemIDs(before, after)
		result["affected_ids"] = affected
		result["affected_count"] = len(affected)
	} else if _, ok := result["affected_count"]; !ok {
		result["affected_count"] = len(arr(result, "affected_ids"))
	}
	return result, nil
}

func snapshotAt(state *State, revision int) (*State, *protocol.Error) {
	if revision < 0 || revision > state.Revision {
		return nil, corruptStorage("validate_revision", "task_journal")
	}
	out := NewState()
	for _, event := range state.Events[:revision] {
		if safeApply(out, event) != nil {
			return nil, corruptStorage("replay_event", "task_journal")
		}
	}
	return out, nil
}

func fingerprintOptions(o map[string]string) Object {
	r := Object{}
	for k, v := range o {
		if k != "request-id" && k != "context" && k != "file" && k != "stdin" {
			r[k] = v
		}
	}
	return r
}
