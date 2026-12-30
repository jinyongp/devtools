package values

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/retention"
	"github.com/jinyongp/devtools/internal/storageupgrade"
	"github.com/jinyongp/devtools/internal/vault"
)

var modernRequestID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func editRevision(profile string, p *vault.Profile, exists bool) string {
	source := "absent/" + profile
	if exists {
		source = p.ID + "/" + p.Generation + "/" + strconv.FormatUint(p.Revision, 10) + "/" + strconv.FormatUint(p.KeyEpoch, 10) + "/" + hex.EncodeToString(p.Tag)
	}
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}
func (s ModernStore) Inspect(ctx context.Context, env string) (ManagedView, *protocol.Error) {
	out := ManagedView{Profile: s.Profile, Env: env, Items: []ManagedItem{}, Bundles: []vault.Bundle{}, PublicPrefixes: FrontendPublicPrefixes()}
	if !project.ValidProfile(s.Profile) {
		return out, protocol.NewError("invalid_argument", "Invalid profile identifier.", 2, nil)
	}
	p, exists, e := s.inspectionProfile(ctx)
	if e != nil {
		return out, e
	}
	state, err := metadataState(p)
	if err != nil {
		return out, VaultError(ctx, err)
	}
	out.Bundles = append([]vault.Bundle{}, p.Bundles...)
	scope := s.editScope(p, exists, time.Now())
	out.EnvTokens = map[string]string{}
	out.BundleTokens = map[string]string{}
	for _, env := range p.Envs {
		out.EnvTokens[env] = scope.environment(env)
	}
	for _, b := range p.Bundles {
		out.BundleTokens[b.Name] = scope.bundle(b.Name)
	}
	ids := map[string]string{}
	for _, v := range p.Values {
		ids[v.Name] = v.ID
	}
	out.Revision = editRevision(s.Profile, p, exists)
	out.Envs = state.EnvNames()
	for _, kind := range []Kind{Variable, Secret} {
		entries, e := state.List(kind, env)
		if e != nil {
			return out, e
		}
		for _, metadata := range entries {
			item := ManagedItem{Metadata: metadata, ValueID: ids[metadata.Key], EditToken: scope.slot(metadata.Key, env, true)}
			if kind == Variable {
				if value, _, e := state.GetVariable(metadata.Key, env); e == nil {
					item.Value = &value
				}
			}
			out.Items = append(out.Items, item)
		}
	}
	return out, nil
}

func (s ModernStore) inspectionProfile(ctx context.Context) (*vault.Profile, bool, *protocol.Error) {
	release, err := maintenance.AcquireQuery(ctx, s.root())
	if err != nil {
		return nil, false, QueryError(ctx, err)
	}
	defer release()
	raw, err := profilekey.Snapshot(s.Directory, s.Profile, "values", vault.MaxDocumentBytes)
	if err != nil {
		return nil, false, storageErrorAt("read_profile", err)
	}
	defer clear(raw)
	var p *vault.Profile
	exists := raw != nil
	if exists {
		p, err = decodeCurrentProfile(raw, s.Profile)
		if err != nil {
			return nil, false, VaultError(ctx, err)
		}
	} else {
		p, err = vault.NewProfile(s.Profile)
		if err != nil {
			return nil, false, VaultError(ctx, err)
		}
	}
	return p, exists, nil
}
func sharedReceiptKey(ctx context.Context, root, vaultID string, master *vault.Material, create bool) (*vault.Material, map[string][]byte, error) {
	if master == nil {
		raw, err := (Store{Directory: filepath.Join(root, "profiles")}).managementKey(create)
		if err != nil {
			return nil, nil, err
		}
		defer clear(raw)
		return vault.NewMaterial(raw), nil, nil
	}
	raw, err := maintenance.Read(filepath.Join(root, "vault", "legacy-verification.json"), vault.MaxDocumentBytes)
	if err == nil {
		key, err := vault.OpenProtected(ctx, master, vaultID, vaultID, vault.MaterialLegacyVerification, raw)
		if err != nil {
			return nil, nil, err
		}
		bytes := key.CopyBytes()
		valid := len(bytes) == 32
		clear(bytes)
		if !valid {
			key.Destroy()
			return nil, nil, vault.ErrInvalid
		}
		return key, nil, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, vault.ErrRecovery
	}
	if !create {
		return nil, nil, vault.ErrKeyMissing
	}
	key, err := vault.NewKey()
	if err != nil {
		return nil, nil, err
	}
	encrypted, err := vault.SealProtected(ctx, master, vaultID, vaultID, vault.MaterialLegacyVerification, key)
	if err != nil {
		key.Destroy()
		return nil, nil, err
	}
	return key, map[string][]byte{"vault/legacy-verification.json": encrypted}, nil
}
func requestMAC(key *vault.Material, c Change) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", vault.ErrInvalid
	}
	defer clear(raw)
	bytes := key.CopyBytes()
	defer clear(bytes)
	if len(bytes) != 32 {
		return "", vault.ErrKeyMissing
	}
	mac := hmac.New(sha256.New, bytes)
	mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil)), nil
}
func (s ModernStore) receiptHeld(ctx context.Context, master *vault.Material, vaultID, id string) (vault.ValueReceipt, ChangeResult, bool, error) {
	legacy := Store{Directory: s.Directory, Profile: s.Profile}
	var receipt vault.ValueReceipt
	var result ChangeResult
	for _, path := range []string{legacy.receiptRelative(id), "backup-receipts/values-" + hex.EncodeToString([]byte(s.Profile)) + "-" + id + ".json"} {
		if len(filepath.Base(path)) > 255 {
			continue
		}
		exact, err := exactLegacyReceipt(filepath.Join(s.root(), path))
		if err != nil {
			return receipt, result, false, err
		}
		if exact {
			return receipt, result, false, storageupgrade.Required("values")
		}
	}
	receipt, found, err := (vault.FileStore{Root: s.root(), VaultID: vaultID, CatalogKey: master}).ReadValueReceiptHeld(ctx, s.receiptRelative(id), valueReceiptScope(id))
	if err != nil {
		return receipt, result, false, err
	}
	if found && (vault.StrictDecode(receipt.Result, &result) != nil || result.Profile != s.Profile) {
		return receipt, result, false, vault.ErrInvalid
	}
	return receipt, result, found, nil
}
func mutateChange(state *Editor, c Change, generateReader io.Reader) (ChangeResult, *protocol.Error) {
	out := ChangeResult{Profile: state.Profile}
	if c.Import != nil && c.Action != "import" {
		return out, protocol.NewError("invalid_argument", "Import input requires the import action.", 2, nil)
	}
	var err *protocol.Error
	switch c.Action {
	case "secret.generate":
		out.Changed, err = state.generateSecret(c.Key, c.Env, c.Generate.Replace, generateReader)
	case "import":
		if c.Import == nil || c.Key != "" || c.Value != nil || len(c.Import.Content) > 500000 || (c.Import.Bundle != "" && !vault.ValidBundleName(c.Import.Bundle)) {
			return out, protocol.NewError("invalid_argument", "Provide bounded import input and options.", 2, nil)
		}
		out.Bundle = c.Import.Bundle
		input, e := ParseDotenv(c.Import.Content)
		if e != nil {
			return out, e
		}
		if c.Import.LayerOnly {
			out.Items, out.Applicable, err = state.PlanImport(input, c.Import.Variables, c.Env, c.Import.Overwrite)
			if err == nil && !c.Import.Preview {
				out.Items, _, err = state.Import(input, c.Import.Variables, c.Env, c.Import.Overwrite)
			}
		} else {
			out.Items, out.Applicable, err = state.batchImport(input, c.Import.Variables, c.Env, c.Import.Overwrite, !c.Import.Preview)
		}
		for _, item := range out.Items {
			if item.Action == "add" || item.Action == "update" {
				out.Changed = true
			}
		}
	case "variable.set", "secret.set":
		if c.Value == nil || c.Key == "" {
			return out, protocol.NewError("invalid_argument", "Provide key and value.", 2, nil)
		}
		kind := Variable
		if c.Action == "secret.set" {
			kind = Secret
		}
		out.Changed, err = state.set(kind, c.Key, c.Env, *c.Value, c.CreateOnly)
	case "variable.unset", "secret.unset":
		if c.Value != nil || !keyPattern.MatchString(c.Key) {
			return out, protocol.NewError("invalid_argument", "Provide a key for removal.", 2, nil)
		}
		kind := Variable
		if c.Action == "secret.unset" {
			kind = Secret
		}
		out.Changed, err = state.Unset(kind, c.Key, c.Env)
	case "env.create", "env.remove":
		if c.Key != "" || c.Value != nil || !project.ValidProfile(c.Env) {
			return out, protocol.NewError("invalid_argument", "Provide an env name.", 2, nil)
		}
		if c.Action == "env.create" {
			out.Changed, err = state.CreateEnv(c.Env)
		} else {
			out.Changed, err = state.RemoveEnv(c.Env)
		}
	default:
		return out, protocol.NewError("invalid_argument", "Unknown value action.", 2, nil)
	}
	if err == nil {
		if c.Action == "secret.set" || c.Action == "secret.generate" {
			if warning := FrontendSecretWarning(c.Key); warning != nil {
				out.Warnings = []Warning{*warning}
			}
		}
		if c.Action == "import" {
			out.Warnings = ImportWarnings(out.Items)
		}
	}
	return out, err
}

func (s ModernStore) replayHeld(ctx context.Context, c Change, p *vault.Profile, key, master *vault.Material, vaultID string) (ChangeResult, bool, *protocol.Error) {
	out := ChangeResult{Profile: s.Profile}
	previous, result, found, err := s.receiptHeld(ctx, master, vaultID, c.RequestID)
	if err != nil {
		return out, false, VaultError(ctx, err)
	}
	if !found {
		return out, false, nil
	}

	if previous.ExpiresAt != 0 && time.Now().Unix() >= previous.ExpiresAt {
		return out, true, failure("request_expired", "The replay window has expired; use a new request UUID.")
	}
	var verify *vault.Material
	if previous.KeyEpoch == 0 {
		verify, _, err = sharedReceiptKey(ctx, s.root(), vaultID, master, false)
	} else if previous.ProfileID == p.ID && previous.KeyEpoch == p.KeyEpoch {
		verify, err = vault.ReceiptKey(key, vaultID, p.ID)
	} else {
		verify, err = (vault.FileStore{Root: s.root(), VaultID: vaultID, CatalogKey: master}).HistoricalReceiptKeyHeld(ctx, previous.ProfileID, previous.KeyEpoch)
	}
	if err != nil {
		return out, true, VaultError(ctx, err)
	}
	defer verify.Destroy()
	fingerprint, e := requestMAC(verify, c)
	if e != nil {
		return out, true, VaultError(ctx, e)
	}
	if !hmac.Equal([]byte(fingerprint), []byte(previous.Fingerprint)) {
		return out, true, failure("request_conflict", "Request ID was used with different input.")
	}
	result.Replayed = true
	return result, true, nil
}

func (s ModernStore) Apply(ctx context.Context, c Change) (outResult ChangeResult, condition *protocol.Error) {
	defer func() { s.recoverChange(condition, c) }()
	out := ChangeResult{Profile: s.Profile}
	if _, e := protocol.ParseEditCondition(c.Revision, c.IfMatch); e != nil {
		return out, e
	}
	if !project.ValidProfile(s.Profile) || (c.RequestID != "" || !c.preview()) && !modernRequestID.MatchString(c.RequestID) || !c.preview() && c.Revision == "" && c.IfMatch == "" {
		return out, protocol.NewError("invalid_argument", "Provide a profile, an edit condition and a request UUID.", 2, nil)
	}
	if c.CreateOnly && (c.Action != "variable.set" && c.Action != "secret.set" || c.Bundle != nil || c.Import != nil) {
		return out, protocol.NewError("invalid_argument", "Create-only requires a value set action.", 2, nil)
	}
	if c.Generate != nil && c.Action != "secret.generate" || c.Action == "secret.generate" && (c.Generate == nil || c.Value != nil || c.Import != nil || c.Bundle != nil || c.CreateOnly) {
		return out, protocol.NewError("invalid_argument", "Provide generation options only for a secret generation action.", 2, nil)
	}
	if c.IfMatch != "" && !c.preview() {
		unlock, e := s.lockWriter(ctx)
		if e != nil {
			return out, e
		}
		defer unlock()
	}
	if c.Generate != nil {
		input := &generationInput{source: s.generateReader}
		defer clear(input.seed[:])
		s.generateReader = input
	}
	for attempt := 0; ; attempt++ {
		retry := false
		result, e := s.applyOnce(ctx, c, &retry)
		if !retry || c.IfMatch == "" || attempt >= 2 {
			return result, e
		}
		s.beforeCommit = nil
	}
}

func (s ModernStore) matchesChange(c Change, p *vault.Profile, exists bool) bool {
	if c.IfMatch == "" {
		return c.preview() && c.Revision == "" || c.Revision == editRevision(s.Profile, p, exists)
	}
	m := s.editScope(p, exists, time.Now())
	if c.Import != nil || c.Bundle != nil {
		return m.matchesBatch(c)
	}
	if c.IfMatch == m.singleToken(c, true) {
		return true
	}
	if exists {
		absent := s.editScope(nil, false, time.Time{})
		return c.IfMatch == absent.singleToken(c, true) && absent.sameSelection(m, c, nil)
	}
	return false
}

func (s ModernStore) applyOnce(ctx context.Context, c Change, retry *bool) (ChangeResult, *protocol.Error) {
	out := ChangeResult{Profile: s.Profile}
	master, vaultID, validate, err := s.writeScope(ctx)
	if err != nil {
		return out, VaultError(ctx, err)
	}
	defer master.Destroy()
	p, key, base, err := s.readForEdit(ctx, master, vaultID)
	if err != nil {
		return out, VaultError(ctx, err)
	}
	defer key.Destroy()
	defer clear(base.original)
	// Receipt reads share one gate with the original profile used for replay.
	releaseRead, err := maintenance.AcquireShared(ctx, s.root())
	if err != nil {
		return out, VaultError(ctx, err)
	}
	current, currentKey, currentExists, err := s.readHeld(ctx, master, vaultID)
	if err != nil {
		releaseRead()
		return out, VaultError(ctx, err)
	}
	var replay ChangeResult
	var found bool
	var replayErr *protocol.Error
	if c.RequestID != "" {
		replay, found, replayErr = s.replayHeld(ctx, c, current, currentKey, master, vaultID)
	}
	currentKey.Destroy()
	baseErr := s.checkBase(base, currentExists)
	releaseRead()
	if replayErr != nil {
		return out, replayErr
	}
	if found {
		return replay, nil
	}
	if baseErr != nil {
		*retry = baseErr.Code == "revision_conflict"
		return out, baseErr
	}
	if !s.matchesChange(c, p, base.exists) {
		return out, failure("revision_conflict", "Profile changed; reload before editing.")
	}
	var token, observed string
	if c.preview() {
		observed = editRevision(s.Profile, p, base.exists)
		token = s.editScope(p, base.exists, time.Now()).batchToken(c)
	}
	var editor *Editor
	defer func() {
		if editor != nil && editor.promoted {
			editor.key.Destroy()
		}
	}()
	stopPrepare := s.measure("prepare")
	_, err = p.Batch(ctx, key, func(m *vault.Mutation) error {
		editor = newEditor(ctx, p, m, key, master, vaultID)
		editor.generateNow = s.generateNow
		if c.Bundle != nil {
			changed, err := editor.bundle(c)
			if err != nil {
				return err
			}
			out.Changed, out.Bundle = changed, c.Bundle.Name
		} else {
			var e *protocol.Error
			out, e = mutateChange(editor, c, s.generateReader)
			if e != nil {
				return e
			}
		}
		if c.Import != nil && c.Import.Bundle != "" && !c.Import.Preview {
			changed, err := editor.importBundle(c.Import.Bundle, out.Items)
			if err != nil {
				return err
			}
			out.Changed = out.Changed || changed
		}
		return nil
	})
	stopPrepare()
	if err != nil {
		if e, ok := err.(*protocol.Error); ok {
			return out, e
		}
		return out, VaultError(ctx, err)
	}
	if c.preview() {
		out.Changed = false
		out.Revision, out.ApplyToken = observed, token
		return out, nil
	}
	if editor.promoted {
		key = editor.key
	}
	publish, err := s.preparePublication(p, key, master, vaultID)
	if err != nil {
		return out, VaultError(ctx, err)
	}
	out.Revision = editRevision(s.Profile, p, true)
	extra := map[string][]byte{}
	var body []byte
	prepareReceipt := func() *protocol.Error {
		var fingerprintKey *vault.Material
		if p.Sealed {
			fingerprintKey, err = vault.ReceiptKey(key, vaultID, p.ID)
		} else {
			fingerprintKey, extra, err = sharedReceiptKey(ctx, s.root(), vaultID, master, true)
		}
		if err != nil {
			return VaultError(ctx, err)
		}
		defer fingerprintKey.Destroy()
		fingerprint, err := requestMAC(fingerprintKey, c)
		if err != nil {
			return VaultError(ctx, err)
		}
		outcome, err := json.Marshal(out)
		if err != nil {
			return storageErrorAt("encode_result", err)
		}
		now := time.Now()
		receipt := vault.ValueReceipt{Fingerprint: fingerprint, Result: outcome, ProfileID: p.ID, KeyEpoch: p.KeyEpoch, CreatedAt: now.Unix(), ExpiresAt: now.Add(retention.ValueReceiptAge).Unix()}
		body, err = json.Marshal(receipt)
		if err != nil {
			return storageErrorAt("encode_receipt", err)
		}
		if master != nil {
			plain := vault.NewMaterial(body)
			clear(body)
			body, err = vault.SealProtected(ctx, master, vaultID, valueReceiptScope(c.RequestID), vault.MaterialValueReceipt, plain)
			plain.Destroy()
			if err != nil {
				return VaultError(ctx, err)
			}
		}
		if extra == nil {
			extra = map[string][]byte{}
		}
		return nil
	}
	// Sealed profiles have a stable per-profile receipt key. Creation of a
	// shared public receipt key must remain serialized across profiles.
	if p.Sealed {
		if e := prepareReceipt(); e != nil {
			return out, e
		}
	}
	if s.beforeCommit != nil {
		s.beforeCommit()
	}
	release, err := s.lockCommit(ctx, base, editor.promoted, validate)
	if err != nil {
		return out, VaultError(ctx, err)
	}
	defer release()
	if failure := profilekey.CheckStorageAddress(ctx, s.root(), s.Profile); failure != nil {
		return out, failure
	}
	current, currentKey, currentExists, err = s.readHeld(ctx, master, vaultID)
	if err != nil {
		return out, VaultError(ctx, err)
	}
	replay, found, replayErr = s.replayHeld(ctx, c, current, currentKey, master, vaultID)
	currentKey.Destroy()
	if replayErr != nil {
		return out, replayErr
	}
	if found {
		return replay, nil
	}
	if e := s.checkBase(base, currentExists); e != nil {
		*retry = e.Code == "revision_conflict"
		return out, e
	}
	if c.Generate != nil && c.Generate.Replace && editor.expiredExactSlot(c.Key, c.Env) {
		return out, failure("value_expired", "The selected layer has expired.")
	}
	if c.IfMatch != "" && !s.matchesChange(c, current, currentExists) {
		return out, failure("revision_conflict", "The selected layer changed or expired. Review it before saving.")
	}
	if !p.Sealed {
		if e := prepareReceipt(); e != nil {
			return out, e
		}
	}
	if master != nil {
		retired, e := (vault.FileStore{Root: s.root(), VaultID: vaultID, CatalogKey: master}).PruneReceiptKeysHeld(ctx, time.Now())
		if e != nil {
			return out, VaultError(ctx, e)
		}
		for path, data := range retired {
			extra[path] = data
		}
	}
	extra[s.receiptRelative(c.RequestID)] = body
	links, err := s.linkFilesHeld(ctx, editor)
	if err != nil {
		return out, VaultError(ctx, err)
	}
	for path, data := range links {
		extra[path] = data
	}
	err = publish(ctx, extra)
	if err != nil {
		return out, VaultError(ctx, err)
	}
	return out, nil
}
