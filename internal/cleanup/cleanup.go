// Package cleanup previews selected local storage retirement with recoverable archives.
package cleanup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/idref"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/retainedbody"
	"github.com/jinyongp/devtools/internal/retention"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/tasks"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/vault"
)

type Engine struct{ Data, Cache, Config string }
type Item struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Profile string `json:"profile"`
	Source  string `json:"source"`
	Bytes   int64  `json:"bytes"`
}
type candidate struct {
	Item
	Stamp string `json:"stamp"`
}
type Plan struct {
	ID        string              `json:"id"`
	Expires   time.Time           `json:"expires"`
	Items     []Item              `json:"items"`
	Retention retention.Inventory `json:"retention"`
}
type snapshot struct {
	ID      string      `json:"id"`
	Expires time.Time   `json:"expires"`
	Profile string      `json:"profile"`
	Items   []candidate `json:"items"`
}
type Archive struct {
	SourceDigest string `json:"source_digest,omitempty"`
	Item
	ArchivedAt time.Time  `json:"archived_at"`
	RestoredAt *time.Time `json:"restored_at"`
	PurgedAt   *time.Time `json:"purged_at"`
}
type Result struct {
	Archives []Archive `json:"archives"`
	Replayed bool      `json:"replayed"`
}
type receipt struct {
	Plan   string      `json:"plan"`
	IDs    []string    `json:"ids"`
	Items  []candidate `json:"items,omitempty"`
	Done   bool        `json:"done"`
	Result Result      `json:"result"`
}

type logStampOwner struct {
	Mode       string `json:"mode"`
	Profile    string `json:"profile"`
	EndedAt    string `json:"ended_at,omitempty"`
	Capture    *bool  `json:"capture_logs,omitempty"`
	ArchiveID  string `json:"archive_id,omitempty"`
	ArchivedAt string `json:"archived_at,omitempty"`
}

type location struct {
	Instance    ports.Instance     `json:"instance"`
	Assignments []ports.Assignment `json:"assignments"`
}

func validID(id string) bool {
	b, e := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	return e == nil && len(b) == 16 && len(id) == 36 && id[8] == '-' && id[13] == '-' && id[18] == '-' && id[23] == '-'
}
func fail(code string, causes ...error) *protocol.Error {
	exit := 3
	switch code {
	case "invalid_argument":
		exit = 2
	case "storage_error":
		exit = 1
	}
	message := map[string]string{
		"preview_expired":   "The cleanup preview has expired. Create a new preview before selecting items.",
		"revision_conflict": "The cleanup source or restore target no longer matches the saved selection. Inspect current state and refresh the preview before a new cleanup.",
		"request_conflict":  "This request ID belongs to a different cleanup selection. Reuse the original selection when recovering a lost response.",
		"archive_not_found": "The selected cleanup archive does not exist in this store. Inspect cleanup archives.",
		"archive_purged":    "The cleanup archive payload was permanently purged and cannot be restored.",
		"retention_active":  "The archive is still within its retention period. Keep it until the purge date.",
	}[code]
	if message == "" {
		message = "Cleanup condition changed or could not be satisfied. Refresh the preview."
	}
	failure := protocol.NewError(code, message, exit, nil)
	if code == "storage_error" {
		var cause error
		if len(causes) != 0 {
			cause = causes[0]
		}
		var inner *protocol.Error
		if errors.As(cause, &inner) && inner.Code == "migration_required" {
			return inner
		}
		return protocol.WithStorageDetails(failure, "cleanup", "access_storage", "cleanup_store", cause)
	}
	return failure
}
func write(path string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	return maintenance.Write(path, b)
}
func digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func (e Engine) writeArchive(ctx context.Context, id string, payload []byte, archive Archive) error {
	kind := "archive_payload"
	if archive.Kind == "completed_process" {
		kind = "process_record"
	}
	if err := (retainedbody.Store{Root: e.Data}).WriteReference(ctx, e.archivePath(id, "payload"), kind, payload); err != nil {
		return err
	}
	return write(e.archivePath(id, "entry.json"), archive)
}

func recordLogOwner(record services.Record) services.ArchivedOwner {
	capture := record.Capture
	return services.ArchivedOwner{Profile: record.Profile, EndedAt: record.EndedAt, Capture: &capture}
}

func logOwnerStamp(owner services.ArchivedOwner, payload []byte) (string, bool) {
	var stampOwner logStampOwner
	if owner.Legacy {
		if !project.ValidProfile(owner.Profile) || !validID(owner.ArchiveID) || owner.ArchivedAt.IsZero() {
			return "", false
		}
		stampOwner = logStampOwner{
			Mode:       "legacy_completed_process",
			Profile:    owner.Profile,
			ArchiveID:  owner.ArchiveID,
			ArchivedAt: owner.ArchivedAt.UTC().Format(time.RFC3339Nano),
		}
	} else {
		if !project.ValidProfile(owner.Profile) || owner.EndedAt == nil || owner.Capture == nil {
			return "", false
		}
		capture := *owner.Capture
		stampOwner = logStampOwner{
			Mode:    "record",
			Profile: owner.Profile,
			EndedAt: owner.EndedAt.UTC().Format(time.RFC3339Nano),
			Capture: &capture,
		}
	}
	encoded, err := json.Marshal(stampOwner)
	if err != nil {
		return "", false
	}
	h := sha256.New()
	_, _ = h.Write(encoded)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(payload)
	return fmt.Sprintf("%x", h.Sum(nil)), true
}

func logOwnerExpired(owner services.ArchivedOwner, now time.Time) bool {
	if owner.Legacy {
		return true
	}
	return owner.Capture != nil && *owner.Capture && owner.EndedAt != nil && now.Sub(*owner.EndedAt) > retention.RawProcessLogAge
}

func (e Engine) executionIDFromProcessSource(path string) string {
	dir := filepath.Dir(path)
	if filepath.Dir(dir) != filepath.Join(e.Data, "processes") {
		return ""
	}
	id := filepath.Base(dir)
	if !validID(id) {
		return ""
	}
	return id
}

func (e Engine) archivePath(id, name string) string {
	return filepath.Join(e.Data, "archives", id, name)
}
func (e Engine) validItem(i Item) bool {
	if !validID(i.ID) || i.Profile != "" && !project.ValidProfile(i.Profile) {
		return false
	}
	switch i.Kind {
	case "missing_instance":
		b, err := hex.DecodeString(i.Source)
		return err == nil && len(b) == 16
	case "completed_tasks":
		return i.Source == profilekey.LegacyPath(filepath.Join(e.Data, "tasks"), i.Profile) || i.Source == profilekey.CanonicalPath(filepath.Join(e.Data, "tasks"), i.Profile)
	case "completed_process", "expired_log":
		name := "record.json"
		if i.Kind == "expired_log" {
			name = "output.log"
		}
		dir := filepath.Dir(i.Source)
		return filepath.Base(i.Source) == name && validID(filepath.Base(dir)) && filepath.Dir(dir) == filepath.Join(e.Data, "processes")
	case "expired_query":
		dir := filepath.Dir(i.Source)
		return (dir == filepath.Join(e.Cache, "task-queries") || dir == filepath.Join(e.Cache, "collections") || dir == filepath.Join(e.Cache, "dashboard", "queries")) && validID(strings.TrimSuffix(filepath.Base(i.Source), ".json")) && strings.HasSuffix(i.Source, ".json")
	case "old_backup":
		var c struct {
			Directory string `json:"directory"`
			Recipient string `json:"recipient"`
		}
		return tasks.ReadPrivate(filepath.Join(e.Config, "backup.json"), &c) == nil && filepath.Dir(i.Source) == c.Directory && strings.HasPrefix(filepath.Base(i.Source), "devtools-") && strings.HasSuffix(i.Source, ".age")
	}
	return false
}
func (e Engine) lock(ctx context.Context) (func(), *protocol.Error) {
	a, err := (services.Store{Data: e.Data}).Lock(ctx)
	if err != nil {
		return nil, fail("storage_error", err)
	}
	b, err := maintenance.Acquire(ctx, e.Data)
	if err != nil {
		a()
		return nil, fail("storage_error", err)
	}
	return func() { b(); a() }, nil
}
func (e Engine) scan(ctx context.Context, profile string) ([]candidate, *protocol.Error) {
	defer progress.Begin(ctx, "Scanning cleanup candidates")()
	items := []candidate{}
	now := time.Now()
	cutoff := now.Add(-retention.CleanupCandidateAge)
	addWithStamp := func(kind, p, path string, b []byte, stamp string) {
		items = append(items, candidate{Item: Item{ID: tasks.ID(), Kind: kind, Profile: p, Source: path, Bytes: int64(len(b))}, Stamp: stamp})
	}
	add := func(kind, p, path string, b []byte) {
		addWithStamp(kind, p, path, b, digest(b))
	}
	// Query snapshots are disposable and have explicit expiry timestamps.
	for _, dir := range e.ownedCacheDirectories() {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fail("storage_error", err)
		}
		for _, entry := range entries {
			if !validID(strings.TrimSuffix(entry.Name(), ".json")) {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			expires, expiryErr := tasks.QueryCacheExpiry(path)
			if expiryErr != nil || expires.IsZero() || !expires.Before(now) {
				continue
			}
			b, err := maintenance.Read(path, 128<<20)
			if err != nil {
				continue
			}
			add("expired_query", "", path, b)
		}
	}
	taskDirectory := filepath.Join(e.Data, "tasks")
	profiles, err := profilekey.Enumerate(taskDirectory, "tasks")
	if err != nil {
		return nil, fail("storage_error", err)
	}
	for _, p := range profiles {
		if profile != "" && profile != p {
			continue
		}
		snapshot, err := e.taskSnapshot(p)
		if err != nil {
			return nil, fail("storage_error", err)
		}
		if snapshot.Data != nil && tasks.ArchiveReady(snapshot.Data, p, cutoff) {
			addWithStamp("completed_tasks", p, snapshot.Source, snapshot.Data, snapshot.Digest)
		}
	}
	manager := services.Store{Data: e.Data}
	records, pe := manager.StoredRecords(ctx)
	if pe != nil {
		return nil, pe
	}
	blocked := manager.RetirementBlocks(ctx, records)
	for _, r := range records {
		if profile != "" && r.Profile != profile {
			continue
		}
		if r.EndedAt == nil {
			continue
		}
		if blocked[r.ID] != "" {
			continue
		}
		base := filepath.Join(e.Data, "processes", r.ID)
		if r.EndedAt.Before(cutoff) {
			b, err := maintenance.Read(filepath.Join(base, "record.json"), 1<<20)
			if err == nil {
				add("completed_process", r.Profile, filepath.Join(base, "record.json"), b)
			}
		}
		if r.Capture && now.Sub(*r.EndedAt) > retention.RawProcessLogAge {
			path := filepath.Join(base, "output.log")
			b, exists, logErr := manager.LogSnapshot(ctx, r.ID)
			if logErr != nil {
				return nil, logErr
			}
			if exists {
				stamp, ok := logOwnerStamp(recordLogOwner(r), b)
				if !ok {
					return nil, fail("storage_error")
				}
				addWithStamp("expired_log", r.Profile, path, b, stamp)
			}
		}
	}
	archived, pe := manager.ArchivedExecutions(ctx, profile)
	if pe != nil {
		return nil, pe
	}
	for _, archivedExecution := range archived {
		if !logOwnerExpired(archivedExecution.Owner, now) {
			continue
		}
		path := filepath.Join(e.Data, "processes", archivedExecution.ID, "output.log")
		b, exists, logErr := manager.LogSnapshot(ctx, archivedExecution.ID)
		if logErr != nil {
			return nil, logErr
		}
		if !exists {
			continue
		}
		stamp, ok := logOwnerStamp(archivedExecution.Owner, b)
		if !ok {
			return nil, fail("storage_error")
		}
		addWithStamp("expired_log", archivedExecution.Owner.Profile, path, b, stamp)
	}
	var config struct {
		Directory string `json:"directory"`
		Recipient string `json:"recipient"`
	}
	if profile == "" && tasks.ReadPrivate(filepath.Join(e.Config, "backup.json"), &config) == nil && filepath.IsAbs(config.Directory) {
		entries, err := os.ReadDir(config.Directory)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fail("storage_error", err)
		}
		type backupFile struct {
			path string
			at   time.Time
		}
		files := []backupFile{}
		for _, entry := range entries {
			stem := strings.TrimSuffix(strings.TrimPrefix(entry.Name(), "devtools-"), ".age")
			if !strings.HasPrefix(entry.Name(), "devtools-") || !strings.HasSuffix(entry.Name(), ".age") || !validID(stem) {
				continue
			}
			info, err := entry.Info()
			if err == nil && info.Mode().IsRegular() {
				files = append(files, backupFile{filepath.Join(config.Directory, entry.Name()), info.ModTime()})
			}
		}
		sort.Slice(files, func(i, j int) bool { return files[i].at.After(files[j].at) })
		for n, f := range files {
			if n < retention.MinimumBackupCopies || !f.at.Before(cutoff) {
				continue
			}
			b, err := readCleanupSource("old_backup", f.path, 128<<20)
			if err == nil {
				add("old_backup", "", f.path, b)
			}
		}
	}
	ps := ports.Store{Directory: filepath.Join(e.Data, "ports")}
	st, pe := ps.Read()
	if pe != nil {
		return nil, pe
	}
	for _, i := range st.Instances {
		if profile != "" && i.Profile != profile {
			continue
		}
		if !missing(i.Directory) || manager.Active(ctx, i.ID) != nil {
			continue
		}
		pinned := false
		if st.Network != nil {
			for _, pin := range st.Network.Pins {
				pinned = pinned || pin.Route.InstanceID == i.ID
			}
		}
		if pinned {
			continue
		}
		value := location{Instance: i, Assignments: []ports.Assignment{}}
		safe := true
		for _, a := range st.Assignments {
			if a.ID != i.ID {
				continue
			}
			if ps.Active(ctx, i.ID, a.Name) != nil {
				safe = false
				break
			}
			free, err := ports.Available(a.Port)
			if err != nil || !free {
				safe = false
				break
			}
			value.Assignments = append(value.Assignments, a)
		}
		if safe {
			b, _ := json.Marshal(value)
			add("missing_instance", i.Profile, i.ID, b)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Kind+items[i].Source < items[j].Kind+items[j].Source })
	return items, nil
}
func missing(path string) bool { _, e := os.Stat(path); return errors.Is(e, os.ErrNotExist) }
func (e Engine) Preview(ctx context.Context, profile string) (Plan, *protocol.Error) {
	var out Plan
	if profile != "" && !project.ValidProfile(profile) {
		return out, fail("invalid_argument")
	}
	budget, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	inspection, _ := vault.PrepareInspection(budget, e.Data)
	defer inspection.Close()
	var publicKey *vault.Material
	if inspection != nil && inspection.Master == nil {
		publicKey, _ = values.PrepareReceiptInspection(budget, e.Data)
	}
	defer publicKey.Destroy()
	// Authentication/IPC is complete. Acquire services -> slot -> maintenance.
	service, lockErr := (services.Store{Data: e.Data}).Lock(ctx)
	if lockErr != nil {
		return out, fail("storage_error", lockErr)
	}
	defer service()
	if inspection != nil {
		slot, err := inspection.Lease(budget)
		if err != nil {
			inspection.Close()
			inspection = nil
		} else {
			defer slot()
		}
	}
	release, lockErr := maintenance.Acquire(ctx, e.Data)
	if lockErr != nil {
		return out, fail("storage_error", lockErr)
	}
	defer release()
	items, err := e.scan(ctx, profile)
	if err != nil {
		return out, err
	}
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return out, condition
	}
	s := snapshot{ID: tasks.ID(), Expires: time.Now().UTC().Add(retention.CleanupPreviewTTL), Profile: profile, Items: items}
	if err := write(filepath.Join(e.Cache, "cleanup", s.ID+".json"), s); err != nil {
		return out, fail("storage_error", err)
	}
	out = Plan{ID: s.ID, Expires: s.Expires, Items: []Item{}, Retention: e.inventoryHeld(budget, profile, inspection, publicKey)}
	for _, c := range items {
		out.Items = append(out.Items, c.Item)
	}
	return out, nil
}

func mergeArchive(result *Result, archive Archive) *protocol.Error {
	for index := range result.Archives {
		if result.Archives[index].ID != archive.ID {
			continue
		}
		if result.Archives[index].Item != archive.Item {
			return fail("storage_error")
		}
		result.Archives[index] = archive
		return nil
	}
	result.Archives = append(result.Archives, archive)
	return nil
}

func (e Engine) validateProgress(selected []candidate, result Result) *protocol.Error {
	allowed := map[string]Item{}
	for _, candidate := range selected {
		allowed[candidate.ID] = candidate.Item
	}
	seen := map[string]bool{}
	for _, archive := range result.Archives {
		item, ok := allowed[archive.ID]
		if !ok || item != archive.Item || seen[archive.ID] {
			return fail("storage_error")
		}
		seen[archive.ID] = true
	}
	return nil
}
func sameCandidateIDs(items []candidate, ids []string) bool {
	if len(items) != len(ids) {
		return false
	}
	got := make([]string, 0, len(items))
	for _, item := range items {
		got = append(got, item.ID)
	}
	sort.Strings(got)
	for i := range ids {
		if got[i] != ids[i] {
			return false
		}
	}
	return true
}

func (e Engine) selectedFromSnapshot(plan snapshot, ids []string) ([]candidate, *protocol.Error) {
	byID := map[string]candidate{}
	for _, c := range plan.Items {
		if _, exists := byID[c.ID]; exists {
			return nil, fail("storage_error")
		}
		byID[c.ID] = c
	}
	selected := make([]candidate, 0, len(ids))
	for _, id := range ids {
		c, ok := byID[id]
		if !ok {
			return nil, fail("invalid_argument")
		}
		if !e.validItem(c.Item) || c.Stamp == "" {
			return nil, fail("invalid_argument")
		}
		selected = append(selected, c)
	}
	sort.Slice(selected, func(i, j int) bool {
		left, right := selected[i].Kind+":"+selected[i].Source, selected[j].Kind+":"+selected[j].Source
		if left == right {
			return selected[i].ID < selected[j].ID
		}
		return left < right
	})
	return selected, nil
}

func (e Engine) archivedCandidate(ctx context.Context, c candidate) (Archive, []byte, bool, *protocol.Error) {
	var archive Archive
	err := tasks.ReadPrivate(e.archivePath(c.ID, "entry.json"), &archive)
	if errors.Is(err, os.ErrNotExist) {
		return archive, nil, false, nil
	}
	if err != nil {
		return archive, nil, false, fail("storage_error")
	}
	if archive.Item != c.Item || archive.RestoredAt != nil || archive.PurgedAt != nil {
		return archive, nil, false, fail("revision_conflict")
	}
	payload, err := (retainedbody.Store{Root: e.Data}).ReadReferenceContext(ctx, e.archivePath(c.ID, "payload"))
	if err != nil {
		return archive, nil, false, fail("storage_error", err)
	}
	if c.Kind == "expired_log" {
		executionID := e.executionIDFromProcessSource(c.Source)
		if executionID == "" {
			return archive, nil, false, fail("storage_error")
		}
		owner, ownerErr := (services.Store{Data: e.Data}).LogOwner(ctx, executionID)
		if ownerErr != nil {
			return archive, nil, false, fail("revision_conflict")
		}
		stamp, ok := logOwnerStamp(owner, payload)
		if !ok || stamp != c.Stamp {
			return archive, nil, false, fail("revision_conflict")
		}
	} else if c.Kind == "completed_process" && archive.SourceDigest != "" {
		if archive.SourceDigest != c.Stamp {
			return archive, nil, false, fail("revision_conflict")
		}
	} else if digest(payload) != c.Stamp {
		return archive, nil, false, fail("revision_conflict")
	}
	return archive, payload, true, nil
}

func (e Engine) Apply(ctx context.Context, planID string, ids []string, requestID string) (Result, *protocol.Error) {
	defer progress.Begin(ctx, "Archiving selected cleanup items")()
	out := Result{Archives: []Archive{}}
	if !idref.UUID.Valid(planID) || !validID(requestID) || len(ids) == 0 {
		return out, fail("invalid_argument")
	}
	release, err := e.lock(ctx)
	if err != nil {
		return out, err
	}
	defer release()

	receiptPath := filepath.Join(e.Data, "cleanup-receipts", requestID+".json")
	var previous receipt
	resumed := false
	if readErr := tasks.ReadPrivate(receiptPath, &previous); readErr == nil {
		resumed = true
		planID, err = idref.Resolve(ctx, idref.UUID, planID, slices.Values([]string{previous.Plan}))
		if err != nil {
			return out, fail("request_conflict")
		}
		ids, err = resolveCleanupItems(ctx, ids, previous.IDs)
		if err != nil {
			if err.Code == "invalid_argument" || ctx.Err() != nil {
				return out, err
			}
			return out, fail("request_conflict")
		}
		if previous.Plan != planID || strings.Join(previous.IDs, ",") != strings.Join(ids, ",") {
			return out, fail("request_conflict")
		}
		if previous.Done {
			previous.Result.Replayed = true
			return previous.Result, nil
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return out, fail("storage_error", readErr)
	}

	var selected []candidate
	if resumed {
		selected = append([]candidate{}, previous.Items...)
		if len(selected) == 0 {
			var plan snapshot
			if readErr := tasks.ReadPrivate(filepath.Join(e.Cache, "cleanup", planID+".json"), &plan); readErr != nil || plan.ID != planID {
				return out, fail("revision_conflict")
			}
			selected, err = e.selectedFromSnapshot(plan, ids)
			if err != nil {
				return out, err
			}
			previous.Items = append([]candidate{}, selected...)
			if err := write(receiptPath, previous); err != nil {
				return out, fail("storage_error", err)
			}
		} else {
			if !sameCandidateIDs(selected, ids) {
				return out, fail("storage_error")
			}
			for _, c := range selected {
				if !e.validItem(c.Item) {
					return out, fail("storage_error")
				}
			}
			sort.Slice(selected, func(i, j int) bool {
				left, right := selected[i].Kind+":"+selected[i].Source, selected[j].Kind+":"+selected[j].Source
				if left == right {
					return selected[i].ID < selected[j].ID
				}
				return left < right
			})
		}
		out = previous.Result
		if out.Archives == nil {
			out.Archives = []Archive{}
		}
		if progressErr := e.validateProgress(selected, out); progressErr != nil {
			return Result{Archives: []Archive{}}, progressErr
		}
		out.Replayed = true
	} else {
		var plan snapshot
		planID, err = resolveCleanupID(ctx, planID, filepath.Join(e.Cache, "cleanup"), ".json")
		if err != nil {
			return out, err
		}
		if tasks.ReadPrivate(filepath.Join(e.Cache, "cleanup", planID+".json"), &plan) != nil || plan.ID != planID || time.Now().After(plan.Expires) {
			return out, fail("preview_expired")
		}
		keys := make([]string, 0, len(plan.Items))
		for _, item := range plan.Items {
			keys = append(keys, item.ID)
		}
		ids, err = resolveCleanupItems(ctx, ids, keys)
		if err != nil {
			return out, err
		}
		selected, err = e.selectedFromSnapshot(plan, ids)
		if err != nil {
			return out, err
		}
		fresh, scanErr := e.scan(ctx, plan.Profile)
		if scanErr != nil {
			return out, scanErr
		}
		current := map[string]candidate{}
		for _, c := range fresh {
			current[c.Kind+":"+c.Source] = c
		}
		for _, c := range selected {
			if _, _, archived, archiveErr := e.archivedCandidate(ctx, c); archiveErr != nil {
				return out, archiveErr
			} else if archived {
				continue
			}
			freshCandidate, ok := current[c.Kind+":"+c.Source]
			if !ok || freshCandidate.Stamp != c.Stamp {
				return out, fail("revision_conflict")
			}
		}
		if condition := protocol.ContextError(ctx.Err()); condition != nil {
			return out, condition
		}
		previous = receipt{Plan: planID, IDs: ids, Items: append([]candidate{}, selected...), Result: out}
		if err := write(receiptPath, previous); err != nil {
			return out, fail("storage_error", err)
		}
	}

	for _, c := range selected {
		if condition := protocol.ContextError(ctx.Err()); condition != nil {
			if len(out.Archives) > 0 {
				condition = protocol.WithEffects(condition, "partial")
			}
			return out, condition
		}
		archive, retireErr := e.retire(ctx, c)
		if retireErr != nil {
			if len(out.Archives) > 0 {
				retireErr = protocol.WithEffects(retireErr, "partial")
			}
			return out, retireErr
		}
		if mergeErr := mergeArchive(&out, archive); mergeErr != nil {
			return out, mergeErr
		}
		progress := receipt{Plan: planID, IDs: ids, Items: append([]candidate{}, selected...), Result: out}
		if err := write(receiptPath, progress); err != nil {
			return out, fail("storage_error", err)
		}
	}
	final := receipt{Plan: planID, IDs: ids, Items: append([]candidate{}, selected...), Done: true, Result: out}
	if err := write(receiptPath, final); err != nil {
		return out, fail("storage_error", err)
	}
	return out, nil
}
func cleanupProcessError(err *protocol.Error) *protocol.Error {
	if err == nil {
		return nil
	}
	switch err.Code {
	case "revision_conflict", "process_not_found", "process_active":
		return fail("revision_conflict")
	case "canceled", "deadline_exceeded":
		return err
	default:
		return fail("storage_error")
	}
}

func (e Engine) retireCompletedProcess(ctx context.Context, c candidate, archive Archive, already bool) (Archive, *protocol.Error) {
	manager := services.Store{Data: e.Data}
	executionID := e.executionIDFromProcessSource(c.Source)
	if executionID == "" {
		return archive, fail("storage_error")
	}
	body, err := maintenance.Read(c.Source, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		if !already {
			return archive, fail("revision_conflict")
		}
		owner, ownerErr := manager.ArchivedOwner(ctx, executionID)
		if ownerErr != nil {
			return archive, cleanupProcessError(ownerErr)
		}
		if owner.Profile != c.Profile {
			return archive, fail("revision_conflict")
		}
		if !owner.Legacy && (owner.ArchiveID != c.ID || !owner.ArchivedAt.Equal(archive.ArchivedAt)) {
			return archive, fail("revision_conflict")
		}
		return archive, nil
	}
	if err != nil || digest(body) != c.Stamp {
		return archive, fail("revision_conflict")
	}
	logical, readErr := manager.RecordBytes(ctx, executionID)
	var record services.Record
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return archive, condition
	}
	if readErr != nil || json.Unmarshal(logical, &record) != nil || record.ID != executionID || record.Profile != c.Profile || record.EndedAt == nil {
		return archive, fail("storage_error")
	}
	if !already {
		if err := e.writeArchive(ctx, c.ID, logical, archive); err != nil {
			return archive, fail("storage_error", err)
		}
	}
	if markerErr := manager.WriteArchiveMarker(ctx, record, c.ID, archive.ArchivedAt); markerErr != nil {
		return archive, protocol.WithEffects(cleanupProcessError(markerErr), "partial")
	}
	if err := removeAndSync(c.Source); err != nil {
		return archive, fail("storage_error", err)
	}
	return archive, nil
}

func (e Engine) retireExpiredLog(ctx context.Context, c candidate, archive Archive, already bool) (Archive, *protocol.Error) {
	executionID := e.executionIDFromProcessSource(c.Source)
	if executionID == "" {
		return archive, fail("storage_error")
	}
	manager := services.Store{Data: e.Data}
	archivePublished := already
	exists, retireErr := manager.RetireLog(ctx, executionID, func(body []byte) *protocol.Error {
		owner, ownerErr := manager.LogOwner(ctx, executionID)
		if ownerErr != nil {
			return cleanupProcessError(ownerErr)
		}
		stamp, ok := logOwnerStamp(owner, body)
		if !ok || stamp != c.Stamp {
			return fail("revision_conflict")
		}
		if !already {
			if err := e.writeArchive(ctx, c.ID, body, archive); err != nil {
				return fail("storage_error", err)
			}
			archivePublished = true
		}
		return nil
	})
	if retireErr != nil {
		if archivePublished {
			retireErr = protocol.WithEffects(retireErr, "partial")
		}
		return archive, retireErr
	}
	if !exists && !already {
		return archive, fail("revision_conflict")
	}
	return archive, nil
}

func (e Engine) retire(ctx context.Context, c candidate) (Archive, *protocol.Error) {
	archive, _, already, archiveErr := e.archivedCandidate(ctx, c)
	if archiveErr != nil {
		return archive, archiveErr
	}
	if !already {
		archive = Archive{Item: c.Item, ArchivedAt: time.Now().UTC(), SourceDigest: c.Stamp}
	}

	switch c.Kind {
	case "completed_tasks":
		return e.retireCompletedTasks(ctx, c, archive, already)
	case "completed_process":
		return e.retireCompletedProcess(ctx, c, archive, already)
	case "expired_log":
		return e.retireExpiredLog(ctx, c, archive, already)
	case "missing_instance":
		ps := ports.Store{Directory: filepath.Join(e.Data, "ports")}
		archivePublished := already
		err := ps.Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
			i := st.ByID(c.Source)
			if i == nil && already {
				return false, nil
			}
			if i == nil || !missing(i.Directory) {
				return false, fail("revision_conflict")
			}
			if condition := (services.Store{Data: e.Data}).Active(ctx, i.ID); condition != nil {
				if canceled := protocol.ContextError(ctx.Err()); canceled != nil {
					return false, canceled
				}
				return false, fail("revision_conflict")
			}
			if st.Network != nil {
				for _, pin := range st.Network.Pins {
					if pin.Route.InstanceID == i.ID {
						return false, fail("pinned")
					}
				}
			}
			value := location{Instance: *i, Assignments: []ports.Assignment{}}
			for _, assignment := range st.Assignments {
				if assignment.ID == i.ID {
					if condition := ps.Active(ctx, i.ID, assignment.Name); condition != nil {
						if canceled := protocol.ContextError(ctx.Err()); canceled != nil {
							return false, canceled
						}
						return false, fail("revision_conflict")
					}
					free, err := ports.Available(assignment.Port)
					if err != nil || !free {
						return false, fail("revision_conflict")
					}
					value.Assignments = append(value.Assignments, assignment)
				}
			}
			body, _ := json.Marshal(value)
			if digest(body) != c.Stamp {
				return false, fail("revision_conflict")
			}
			if !already {
				if err := e.writeArchive(ctx, c.ID, body, archive); err != nil {
					return false, fail("storage_error", err)
				}
				archivePublished = true
			}
			instances := []ports.Instance{}
			assignments := []ports.Assignment{}
			for _, instance := range st.Instances {
				if instance.ID != c.Source {
					instances = append(instances, instance)
				}
			}
			for _, assignment := range st.Assignments {
				if assignment.ID != c.Source {
					assignments = append(assignments, assignment)
				}
			}
			st.Instances = instances
			st.Assignments = assignments
			return true, nil
		})
		if archivePublished {
			err = protocol.WithEffects(err, "partial")
		}
		return archive, err
	}

	body, err := readCleanupSource(c.Kind, c.Source, 128<<20)
	if errors.Is(err, os.ErrNotExist) && already {
		return archive, nil
	}
	if err != nil || digest(body) != c.Stamp {
		return archive, fail("revision_conflict")
	}
	if !already {
		if err := e.writeArchive(ctx, c.ID, body, archive); err != nil {
			return archive, fail("storage_error", err)
		}
	}
	if err := removeAndSync(c.Source); err != nil {
		return archive, fail("storage_error", err)
	}
	return archive, nil
}

func (e Engine) Archives() ([]Archive, *protocol.Error) {
	items := []Archive{}
	entries, err := os.ReadDir(filepath.Join(e.Data, "archives"))
	if errors.Is(err, os.ErrNotExist) {
		return items, nil
	}
	if err != nil {
		return nil, fail("storage_error", err)
	}
	for _, entry := range entries {
		if !validID(entry.Name()) {
			continue
		}
		var a Archive
		if err := tasks.ReadPrivate(e.archivePath(entry.Name(), "entry.json"), &a); err != nil {
			return nil, fail("storage_error", err)
		}
		items = append(items, a)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ArchivedAt.Before(items[j].ArchivedAt) })
	return items, nil
}
func (e Engine) restoreCompletedProcess(ctx context.Context, archive Archive, payload []byte) *protocol.Error {
	executionID := e.executionIDFromProcessSource(archive.Source)
	if executionID == "" {
		return fail("storage_error")
	}
	var record services.Record
	if json.Unmarshal(payload, &record) != nil || record.ID != executionID || record.Profile != archive.Profile || record.EndedAt == nil {
		return fail("storage_error")
	}
	manager := services.Store{Data: e.Data}
	existing, err := manager.RecordBytes(ctx, executionID)
	if err == nil {
		if digest(existing) != digest(payload) {
			return fail("revision_conflict")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fail("storage_error", err)
	} else if err := manager.RestoreRecord(ctx, record); err != nil {
		return fail("storage_error", err)
	}
	finalize, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if markerErr := manager.RemoveArchiveMarker(finalize, executionID, archive.ID); markerErr != nil {
		return protocol.WithEffects(cleanupProcessError(markerErr), "unknown")
	}
	return nil
}

func (e Engine) Restore(ctx context.Context, id string) (Archive, bool, *protocol.Error) {
	defer progress.Begin(ctx, "Restoring archived data")()
	var a Archive
	if !idref.UUID.Valid(id) {
		return a, false, fail("invalid_argument")
	}
	release, err := e.lock(ctx)
	if err != nil {
		return a, false, err
	}
	defer release()
	id, err = resolveCleanupID(ctx, id, filepath.Join(e.Data, "archives"), "")
	if err != nil {
		return a, false, err
	}
	if tasks.ReadPrivate(e.archivePath(id, "entry.json"), &a) != nil || a.ID != id {
		return a, false, fail("archive_not_found")
	}
	valid := e.validItem(a.Item)
	if a.Kind == "old_backup" {
		// Restoration uses the recorded source, independently of a later change
		// to the directory used for new backup cleanup previews.
		name := filepath.Base(a.Source)
		valid = validID(a.ID) && a.Profile == "" && filepath.IsAbs(a.Source) &&
			strings.HasPrefix(name, "devtools-") && strings.HasSuffix(name, ".age") &&
			validID(strings.TrimSuffix(strings.TrimPrefix(name, "devtools-"), ".age"))
	}
	if !valid {
		return a, false, fail("invalid_argument")
	}
	if a.PurgedAt != nil {
		return a, false, fail("archive_purged")
	}
	if a.RestoredAt != nil {
		return a, false, nil
	}
	b, er := (retainedbody.Store{Root: e.Data}).ReadReferenceContext(ctx, e.archivePath(id, "payload"))
	if er != nil {
		return a, false, fail("storage_error", er)
	}
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return a, false, condition
	}
	switch a.Kind {
	case "missing_instance":
		var value location
		if json.Unmarshal(b, &value) != nil {
			return a, false, fail("storage_error")
		}
		ps := ports.Store{Directory: filepath.Join(e.Data, "ports")}
		err = ps.Update(ctx, func(st *ports.State) (bool, *protocol.Error) {
			if instance := st.ByID(value.Instance.ID); instance != nil {
				present := location{Instance: *instance, Assignments: []ports.Assignment{}}
				for _, assignment := range st.Assignments {
					if assignment.ID == instance.ID {
						present.Assignments = append(present.Assignments, assignment)
					}
				}
				same, _ := json.Marshal(present)
				if digest(same) == digest(b) {
					return false, nil
				}
				return false, fail("revision_conflict")
			}
			if st.Find(value.Instance.Profile, "", value.Instance.Directory) != nil {
				return false, fail("revision_conflict")
			}
			for _, assignment := range value.Assignments {
				free, e := ports.Available(assignment.Port)
				if e != nil || !free {
					return false, fail("revision_conflict")
				}
			}
			st.Instances = append(st.Instances, value.Instance)
			st.Assignments = append(st.Assignments, value.Assignments...)
			return true, nil
		})
		if err != nil {
			return a, false, err
		}
	case "completed_tasks":
		if restoreErr := e.restoreCompletedTasks(a, b); restoreErr != nil {
			return a, false, restoreErr
		}
	case "completed_process":
		if restoreErr := e.restoreCompletedProcess(ctx, a, b); restoreErr != nil {
			return a, false, restoreErr
		}
	case "expired_log":
		executionID := e.executionIDFromProcessSource(a.Source)
		if executionID == "" {
			return a, false, fail("storage_error")
		}
		if restoreErr := (services.Store{Data: e.Data}).RestoreLog(ctx, executionID, b); restoreErr != nil {
			return a, false, cleanupProcessError(restoreErr)
		}
	default:
		existing, readErr := readCleanupSource(a.Kind, a.Source, 128<<20)
		if readErr == nil && digest(existing) != digest(b) {
			return a, false, fail("revision_conflict")
		}
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return a, false, fail("storage_error", readErr)
		}
		if readErr != nil {
			if err := restoreCleanupSource(a.Kind, a.Source, b); err != nil {
				return a, false, fail("storage_error", err)
			}
		}
	}
	now := time.Now().UTC()
	a.RestoredAt = &now
	if err := write(e.archivePath(id, "entry.json"), a); err != nil {
		return a, false, fail("storage_error", err)
	}
	return a, true, nil
}
func (e Engine) Purge(ctx context.Context, id string) (Archive, bool, *protocol.Error) {
	defer progress.Begin(ctx, "Removing the selected archive")()
	var a Archive
	if !idref.UUID.Valid(id) {
		return a, false, fail("invalid_argument")
	}
	release, err := e.lock(ctx)
	if err != nil {
		return a, false, err
	}
	defer release()
	id, err = resolveCleanupID(ctx, id, filepath.Join(e.Data, "archives"), "")
	if err != nil {
		return a, false, err
	}
	if tasks.ReadPrivate(e.archivePath(id, "entry.json"), &a) != nil || a.ID != id {
		return a, false, fail("archive_not_found")
	}
	if a.PurgedAt != nil {
		return a, false, nil
	}
	if time.Since(a.ArchivedAt) < retention.ArchivePurgeAge {
		return a, false, fail("retention_active")
	}
	if er := os.Remove(e.archivePath(id, "payload")); er != nil && !errors.Is(er, os.ErrNotExist) {
		return a, false, fail("storage_error", er)
	}
	now := time.Now().UTC()
	a.PurgedAt = &now
	if err := write(e.archivePath(id, "entry.json"), a); err != nil {
		return a, false, fail("storage_error", err)
	}
	return a, true, nil
}
