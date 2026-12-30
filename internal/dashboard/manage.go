package dashboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/jinyongp/devtools/internal/archivekey"
	"github.com/jinyongp/devtools/internal/backup"
	"github.com/jinyongp/devtools/internal/cleanup"
	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/paths"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/tasks"
	"github.com/jinyongp/devtools/internal/values"
)

type actionRequest struct {
	Vault   *vaultActionRequest `json:"vault,omitempty"`
	Domain  string              `json:"domain"`
	Profile string              `json:"profile"`
	Action  string              `json:"action"`
	Target  string              `json:"target"`
	Body    tasks.Object        `json:"body"`
	Options map[string]string   `json:"options"`
	Change  *values.Change      `json:"change,omitempty"`
	Process *services.Request   `json:"process,omitempty"`
	Cleanup *cleanupRequest     `json:"cleanup,omitempty"`
	Backup  *backupRequest      `json:"backup,omitempty"`
	Network *networkRequest     `json:"network,omitempty"`
}
type cleanupRequest struct {
	Action    string   `json:"action"`
	Plan      string   `json:"plan"`
	IDs       []string `json:"ids"`
	ID        string   `json:"id"`
	RequestID string   `json:"request_id"`
}
type backupRequest struct {
	Action    string `json:"action"`
	File      string `json:"file"`
	Identity  string `json:"identity_file"`
	Source    string `json:"source_profile"`
	Replace   bool   `json:"replace"`
	Digest    string `json:"digest"`
	RequestID string `json:"request_id"`
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Dashboard sessions manage definitions and interventions; agents own execution.
func managementTaskAction(action string) bool {
	switch action {
	case "task.add", "task.update", "task.depends", "task.cancel", "task.reopen",
		"workstream.create", "workstream.update", "workstream.depends", "workstream.cancel", "workstream.reopen",
		"workstream.activate", "workstream.close", "workstream.edited", "spec.set", "plan.set", "run.revoked":
		return true
	}
	return false
}

func (s *Server) cleanupEngine() cleanup.Engine {
	d, _ := paths.Current()
	return cleanup.Engine{Data: filepath.Dir(s.data), Cache: s.cacheRoot, Config: d.Config}
}

func (s *Server) apiError(w http.ResponseWriter, e *protocol.Error) {
	status := 400
	if e.Code == "revision_conflict" || e.Code == "request_conflict" || e.Code == "no_change" || e.Code == "claim_conflict" {
		status = 409
	}
	if e.ExitCode == 1 {
		status = 500
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	operation := "dashboard"
	if value, ok := e.Details["operation"].(string); ok {
		operation = value
	}
	invocation := protocol.InvocationContext{Operation: operation}
	if dirs, err := paths.Current(); err == nil {
		invocation.IsolatedRoot = dirs.IsolatedRoot
	}
	e = protocol.Public(e, operation)
	e.Details = protocol.BindGuidance(e.Details, invocation, s.resolveAction).(map[string]any)
	_ = protocol.Failure(w, e)
}
func (s *Server) invalidAction(w http.ResponseWriter) {
	s.apiError(w, protocol.NewError("invalid_argument", "Provide a valid structured action request.", 2, nil))
}
func (s *Server) valueStore(profile string) values.ModernStore {
	return values.CurrentStore(filepath.Join(filepath.Dir(s.data), "profiles"), profile)
}

func (s *Server) validateProjectCommand(ctx context.Context, p project.Context, name string, envOverride *string) *protocol.Error {
	return s.checkSelectedProjectCommand(ctx, p, name, envOverride, nil, true)
}
func (s *Server) preflightProjectCommand(ctx context.Context, p project.Context, name string, envOverride *string) *protocol.Error {
	return s.checkSelectedProjectCommand(ctx, p, name, envOverride, nil, false)
}

// projectUpWords is what the dashboard asks for when it starts a command.
func projectUpWords(names []string) []string { return append([]string{"project", "up"}, names...) }

// hostCommand refuses to run a host command in Docker mode, where the
// dashboard's own process is in the devtools container.
func (s *Server) hostCommand(name string) *protocol.Error {
	if s.docker == nil {
		return nil
	}
	remedy := protocol.Action{Argv: append([]string{"devtools"}, projectUpWords([]string{name})...), Message: "Run it on the host, outside the devtools service.", Effect: "system_write", Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
	return protocol.NewError("host_command_in_docker_mode", name+" is not a Compose target; the devtools service runs only Compose targets.", 3, map[string]any{"reason": "host_command", "commands": []string{name}, "remedies": []protocol.Remedy{remedy}})
}

func (s *Server) checkSelectedProjectCommand(ctx context.Context, p project.Context, name string, envOverride, bundle *string, validate bool) *protocol.Error {
	current, err := profilekey.ResolveProject(filepath.Dir(s.data), p.Root, "")
	if err != nil {
		return err
	}
	if current.Root != p.Root || current.Profile != p.Profile {
		return protocol.NewError("instance_conflict", "Project identity changed.", 3, nil)
	}
	if err := execution.DockerModeError(current, []string{name}, current.Root, "system_write", projectUpWords); err != nil {
		return err
	}
	if err := s.hostCommand(name); err != nil {
		return err
	}
	command, err := execution.ResolveConfigured(current, name, envOverride, nil)
	if err != nil {
		return err
	}
	if bundle != nil {
		command.Selection = *bundle
	}
	configRoot := ""
	if len(command.Bind)+len(command.Serve) > 0 {
		dirs, pathErr := paths.Current()
		if pathErr != nil {
			return protocol.NewError("io_error", "Cannot resolve user directories.", 1, nil)
		}
		configRoot = dirs.Config
	}
	dependencies, err := (services.Store{Data: filepath.Dir(s.data)}).ExecutionDependencies(command, configRoot)
	if err != nil {
		return err
	}
	if validate {
		return execution.Validate(ctx, command, dependencies, os.Environ())
	}
	return execution.Preflight(ctx, command, dependencies, os.Environ())
}

func (s *Server) action(w http.ResponseWriter, r *http.Request) {
	kind, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil || kind != "application/json" {
		s.invalidAction(w)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	raw, readErr := io.ReadAll(r.Body)
	defer clear(raw)
	if readErr != nil {
		s.invalidAction(w)
		return
	}
	if _, decodeErr := tasks.Decode(string(raw)); decodeErr != nil {
		s.invalidAction(w)
		return
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var req actionRequest
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || (!project.ValidProfile(req.Profile) && !((req.Domain == "cleanup" || req.Domain == "vault") && req.Profile == "")) {
		s.invalidAction(w)
		return
	}
	if req.Vault != nil && req.Domain != "vault" || req.Cleanup != nil && req.Domain != "cleanup" || req.Backup != nil && req.Domain != "backup" || req.Network != nil && req.Domain != "network" {
		s.invalidAction(w)
		return
	}
	var profileName string
	if req.Profile != "" {
		profile, failure := profilekey.ResolveName(filepath.Dir(s.data), req.Profile)
		if failure != nil {
			s.apiError(w, failure)
			return
		}
		profileName, req.Profile = profile.Name, profile.Storage
	}
	var result any
	var err *protocol.Error
	switch req.Domain {
	case "vault":
		if req.Vault == nil || req.Process != nil || req.Change != nil || req.Action != "" || req.Target != "" || len(req.Body) > 0 || len(req.Options) > 0 {
			s.invalidAction(w)
			return
		}
		result, err = s.vaultAction(r.Context(), req.Vault)
	case "network":
		if req.Network == nil || req.Process != nil || req.Change != nil || req.Action != "" || req.Target != "" || len(req.Body) > 0 || len(req.Options) > 0 {
			s.invalidAction(w)
			return
		}
		result, err = s.networkAction(r.Context(), *req.Network)
	case "cleanup", "backup":
		if req.Process != nil || req.Change != nil || req.Action != "" || req.Target != "" || len(req.Body) > 0 || len(req.Options) > 0 {
			s.invalidAction(w)
			return
		}
		if req.Domain == "cleanup" {
			if req.Cleanup == nil {
				s.invalidAction(w)
				return
			}
			q := req.Cleanup
			engine := s.cleanupEngine()
			switch q.Action {
			case "apply":
				result, err = engine.Apply(r.Context(), q.Plan, q.IDs, q.RequestID)
			case "restore":
				result, _, err = engine.Restore(r.Context(), q.ID)
			case "purge":
				result, _, err = engine.Purge(r.Context(), q.ID)
			default:
				s.invalidAction(w)
				return
			}
		} else {
			if req.Backup == nil {
				s.invalidAction(w)
				return
			}
			result, err = s.backupAction(r.Context(), req.Profile, *req.Backup)
		}
	case "process":
		if req.Process == nil || req.Change != nil || req.Action != "" || req.Target != "" || len(req.Body) > 0 || len(req.Options) > 0 {
			s.invalidAction(w)
			return
		}
		manager := services.Store{Data: filepath.Dir(s.data), PrepareInput: s.prepareManagedInput}
		if directories, e := paths.Current(); e == nil {
			manager.IsolatedRoot = directories.IsolatedRoot
		}
		if req.Process.Action == "start" || req.Process.Action == "restart" || req.Process.Action == "stop" {
			saved, e := manager.InspectRequest(r.Context(), req.Process.RequestID)
			if e != nil && e.Code != "request_not_found" {
				s.apiError(w, e)
				return
			}
			// The saved operation's scope remains authoritative after config edits.
			// Legacy receipts without scope use the existing guarded path below.
			if saved.Result != nil && saved.Result.Item.Profile != "" && saved.Result.Item.Profile != req.Profile {
				s.invalidAction(w)
				return
			}
			if out, recovered, e := manager.RecoverCompleted(r.Context(), *req.Process, req.Process.Directory, network.PrepareAuto); recovered || e != nil {
				result, err = out, e
				break
			}
		}
		if req.Process.Action == "start" {
			p, e := profilekey.ResolveProject(filepath.Dir(s.data), req.Process.Directory, "")
			if e != nil {
				s.apiError(w, e)
				return
			}
			if p.Profile != req.Profile {
				s.invalidAction(w)
				return
			}
			// Refuse a Compose target before the start receipt and attempt exist.
			if e := execution.DockerModeError(p, []string{req.Process.Command}, p.Root, "system_write", projectUpWords); e != nil {
				s.apiError(w, e)
				return
			}
			if e := s.hostCommand(req.Process.Command); e != nil {
				s.apiError(w, e)
				return
			}
			req.Process.Directory = p.Root
			command, env := req.Process.Command, req.Process.Env
			req.Process.BeforeStart = func(ctx context.Context) *protocol.Error {
				return s.checkSelectedProjectCommand(ctx, p, command, env, req.Process.Bundle, false)
			}
		} else {
			record, e := manager.Status(r.Context(), req.Process.ID)
			if e != nil {
				s.apiError(w, e)
				return
			}
			if record.Profile != req.Profile {
				s.invalidAction(w)
				return
			}
			if req.Process.Action == "restart" {
				if record.ProxyMode {
					s.apiError(w, protocol.NewError("network_preparation_required", "Restart this proxy-enabled execution with devtools process restart so the initiating CLI can prepare DNS and the complete binding snapshot before stopping it.", 3, nil))
					return
				}
				envOverride := req.Process.Env
				bundleOverride := req.Process.Bundle
				req.Process.RestartPreflight = func(ctx context.Context, old services.Record, phase services.RestartPhase) *protocol.Error {
					env := envOverride
					if env == nil {
						env = old.EnvOverride
					}
					bundle := bundleOverride
					if bundle == nil {
						bundle = old.BundleOverride
					}
					snapshot := project.Context{Root: old.Directory, Profile: old.Profile}
					switch phase {
					case services.RestartBeforeStop:
						return s.checkSelectedProjectCommand(ctx, snapshot, old.Command, env, bundle, true)
					case services.RestartBeforeStart:
						return s.checkSelectedProjectCommand(ctx, snapshot, old.Command, env, bundle, false)
					default:
						return protocol.NewError("internal_error", "Invalid restart preflight phase.", 1, nil)
					}
				}
			}
		}
		if req.Process.Action == "check" {
			if req.Process.Directory != "" || req.Process.Command != "" || req.Process.Env != nil || req.Process.Capture != nil || req.Process.Bundle != nil {
				s.invalidAction(w)
				return
			}
			result, err = manager.Check(r.Context(), req.Process.ID)
		} else {
			result, err = manager.Apply(r.Context(), *req.Process)
		}
	case "values":
		if req.Process != nil || req.Change == nil || req.Action != "" || req.Target != "" || len(req.Body) > 0 || len(req.Options) > 0 {
			s.invalidAction(w)
			return
		}
		result, err = s.valueStore(req.Profile).Apply(r.Context(), *req.Change)
	case "task":
		preview := req.Action == "workstream.edited" && req.Options["dry-run"] == "true"
		create := req.Action == "task.add" || req.Action == "workstream.create"
		revision, hasRevision := req.Options["if-revision"]
		match, hasMatch := req.Options["if-match"]
		validCondition := !hasRevision && !hasMatch && create || hasRevision && revision != "" && !hasMatch || hasMatch && match != "" && !hasRevision && !create
		if req.Process != nil || req.Change != nil || !managementTaskAction(req.Action) || (!preview && req.Options["request-id"] == "") || !validCondition {
			s.invalidAction(w)
			return
		}
		for k := range req.Options {
			switch k {
			case "request-id", "if-revision", "if-match", "expected-run":
			case "dry-run":
				if req.Action != "workstream.edited" || (req.Options[k] != "true" && req.Options[k] != "false") {
					s.invalidAction(w)
					return
				}
			default:
				s.invalidAction(w)
				return
			}
		}
		result, err = (tasks.Store{Directory: s.data, Profile: req.Profile, Cache: s.cache}).Execute(r.Context(), tasks.Request{Action: req.Action, Target: req.Target, Body: req.Body, Options: req.Options})
	default:
		s.invalidAction(w)
		return
	}
	if err != nil {
		s.apiError(w, err)
		return
	}
	switch data := result.(type) {
	case services.Record:
		data.Profile = profileName
		result = data
	case services.Result:
		if data.Item.Profile != "" {
			data.Item.Profile = profileName
		}
		result = data
	}
	if req.Domain == "network" || req.Domain == "process" && req.Process != nil && req.Process.Action != "check" {
		bounded, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
		_, _ = s.cleanupEngine().Maintain(bounded, req.Profile, 32, false)
		cancel()
	}
	s.mu.Lock()
	s.results = nil
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	invocation := protocol.InvocationContext{Profile: req.Profile, ProfileKnown: req.Profile != ""}
	if dirs, err := paths.Current(); err == nil {
		invocation.IsolatedRoot = dirs.IsolatedRoot
	}
	_ = protocol.Success(w, protocol.BindGuidance(result, invocation, s.resolveAction))
}

func backupStorageError(message string, cause error) *protocol.Error {
	return protocol.WithStorageDetails(protocol.NewError("storage_error", message, 1, nil), "backup", "access_storage", "backup_store", cause)
}

// Create uses a request-specific output and durable intent so uncertain HTTP
// responses can be retried without producing additional encrypted files.
func (s *Server) backupAction(ctx context.Context, profile string, q backupRequest) (any, *protocol.Error) {
	c := s.cleanupEngine()
	engine := backup.Engine{Data: c.Data, Config: c.Config, Cache: c.Cache, VaultMaster: values.SessionMaster(c.Data)}
	if q.Action == "restore" {
		if (q.Digest != "") != (q.RequestID != "") {
			return nil, protocol.NewError("invalid_argument", "Apply requires digest and request ID.", 2, nil)
		}
		source := q.Source
		if source == "" {
			source = profile
		}
		return engine.Restore(ctx, q.File, q.Identity, source, profile, q.Digest, q.RequestID, q.Replace)
	}
	if q.Action != "create" || !uuidPattern.MatchString(q.RequestID) || q.File != "" || q.Identity != "" || q.Source != "" || q.Digest != "" || q.Replace {
		return nil, protocol.NewError("invalid_argument", "Provide a backup action and request UUID.", 2, nil)
	}
	unlock, e := tasks.Lock(ctx, filepath.Join(c.Data, "backup-http.lock"))
	if e != nil {
		return nil, backupStorageError("Cannot coordinate backup.", e)
	}
	defer unlock()
	config, configErr := engine.Status()
	if configErr != nil {
		return nil, configErr
	}
	if !config.Configured {
		return nil, protocol.NewError("backup_not_configured", "Configure backup location and recipient with devtools backup configure.", 3, nil)
	}
	path := filepath.Join(config.Directory, "devtools-"+q.RequestID+".age")
	intent := filepath.Join(c.Data, "backup-http", q.RequestID+".json")
	b, _ := json.Marshal(map[string]string{"profile": profile, "path": path})
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(b))
	var previous struct {
		Fingerprint string `json:"fingerprint"`
		Completed   bool   `json:"completed"`
	}
	complete := func() error {
		b, _ := json.Marshal(map[string]any{"fingerprint": fingerprint, "completed": true})
		return maintenance.Write(intent, b)
	}
	if e = tasks.ReadPrivate(intent, &previous); e == nil {
		if previous.Fingerprint != fingerprint {
			return nil, protocol.NewError("request_conflict", "Request ID belongs to another backup.", 3, nil)
		}
		if previous.Completed {
			return map[string]any{"path": path, "replayed": true}, nil
		}
		if _, e = maintenance.Read(path, 128<<20); e == nil {
			if e = complete(); e != nil {
				return nil, backupStorageError("Cannot store backup result.", e)
			}
			return map[string]any{"path": path, "replayed": true}, nil
		} else if !errors.Is(e, os.ErrNotExist) {
			return nil, protocol.WithStorageDetails(protocol.NewError("backup_error", "Cannot read backup output.", 1, nil), "backup", "read_archive", "archive_output", e)
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return nil, backupStorageError("Cannot read backup intent.", e)
	} else {
		if _, e = os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
			return nil, protocol.NewError("request_conflict", "Backup output already exists.", 3, nil)
		}
	}
	if !archivekey.IsHybridRecipient(config.Recipient) {
		return nil, backup.LegacyRecipientError()
	}
	raw, _ := json.Marshal(map[string]string{"fingerprint": fingerprint})
	if e = maintenance.Write(intent, raw); e != nil {
		return nil, backupStorageError("Cannot store backup intent.", e)
	}
	if e = os.MkdirAll(config.Directory, 0700); e != nil {
		return nil, protocol.WithStorageDetails(protocol.NewError("backup_error", "Cannot prepare backup directory.", 1, nil), "backup", "create_directory", "archive_output", e)
	}
	if _, err := engine.Create(ctx, profile, path, ""); err != nil {
		return nil, err
	}
	if e = complete(); e != nil {
		return nil, backupStorageError("Cannot store backup result.", e)
	}
	return map[string]any{"path": path, "replayed": false}, nil
}
