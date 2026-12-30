// Package dashboard serves the authenticated local management interface.
package dashboard

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/paths"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/profilekey"
	profilecatalog "github.com/jinyongp/devtools/internal/profiles"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/retention"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/tasks"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/vault"
)

//go:embed assets/*
var assets embed.FS

const authProtocol = 9

// Embedded assets identify the UI even for local builds without a release version.
var assetVersion = sync.OnceValue(func() string {
	h := sha256.New()
	entries, err := assets.ReadDir("assets")
	if err != nil {
		panic(err)
	}
	for _, entry := range entries {
		content, err := assets.ReadFile("assets/" + entry.Name())
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(h, "%s\x00%d\x00", entry.Name(), len(content))
		h.Write(content)
	}
	return hex.EncodeToString(h.Sum(nil))
})

func compatibleServer(status tasks.Object) bool {
	return status["auth_protocol"] == float64(authProtocol) && status["asset_version"] == assetVersion() && status["task_protocol"] == float64(tasks.ProjectionVersion)
}

type Registry struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	Token   string `json:"token"`
}

func token() string {
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func fail() *protocol.Error {
	return protocol.NewError("dashboard_error", "Cannot manage the local dashboard server.", 1, nil)
}
func storageFailure(cause error) *protocol.Error {
	return protocol.WithStorageDetails(protocol.NewError("dashboard_error", "Cannot use the dashboard directory in the devtools cache.", 1, nil), "dashboard", "access_storage", "cache_directory", cause)
}

// checkWritable writes and removes one block, which also fails on a full disk
// that still accepts an empty file.
func checkWritable(dir string) error {
	path := filepath.Join(dir, "start-check.json")
	defer os.Remove(path)
	return tasks.WritePrivate(path, strings.Repeat(" ", 4096))
}
func admin(ctx context.Context, r Registry, action string) (tasks.Object, error) {
	body, _ := json.Marshal(tasks.Object{"action": action})
	req, e := http.NewRequestWithContext(ctx, "POST", r.Address+"/admin", bytes.NewReader(body))
	if e != nil {
		return nil, e
	}
	req.Header.Set("Authorization", "Bearer "+r.Token)
	client := http.Client{Timeout: time.Second}
	res, e := client.Do(req)
	if e != nil {
		return nil, e
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("dashboard unavailable")
	}
	var o tasks.Object
	e = json.NewDecoder(res.Body).Decode(&o)
	return o, e
}

// Status reads the dashboard registry and probes a live server without creating
// locks, directories, sessions, or login links.
func Status(ctx context.Context, cache string) (tasks.Object, *protocol.Error) {
	path := filepath.Join(cache, "dashboard", "server.json")
	r := Registry{}
	if e := tasks.ReadPrivate(path, &r); e != nil {
		if errors.Is(e, os.ErrNotExist) {
			return tasks.Object{"running": false, "server_id": nil}, nil
		}
		return nil, storageFailure(e)
	}
	status, e := admin(ctx, r, "status")
	if e != nil || status["server_id"] != r.ID {
		return tasks.Object{"running": false, "server_id": nil}, nil
	}
	return tasks.Object{"running": true, "server_id": r.ID}, nil
}

func Manage(ctx context.Context, action, cache, data, profile string) (tasks.Object, *protocol.Error) {
	return ManageWithRoot(ctx, action, cache, data, profile, "")
}

func ManageWithRoot(ctx context.Context, action, cache, data, profile, isolatedRoot string) (tasks.Object, *protocol.Error) {
	return manage(ctx, action, cache, data, profile, isolatedRoot, "")
}

func UpgradeWithRoot(ctx context.Context, cache, data, isolatedRoot, build string) (tasks.Object, *protocol.Error) {
	if build == "" {
		return tasks.Object{"changed": false}, nil
	}
	dir := filepath.Join(cache, "dashboard")
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return tasks.Object{"changed": false}, nil
	}
	return manage(ctx, "upgrade", cache, data, "", isolatedRoot, build)
}

func manage(ctx context.Context, action, cache, data, profile, isolatedRoot, build string) (tasks.Object, *protocol.Error) {
	if action == "status" {
		return Status(ctx, cache)
	}
	dir := filepath.Join(cache, "dashboard")
	unlock, e := tasks.Lock(ctx, filepath.Join(dir, "start.lock"))
	if e != nil {
		return nil, storageFailure(e)
	}
	defer unlock()
	path := filepath.Join(dir, "server.json")
	r := Registry{}
	readErr := tasks.ReadPrivate(path, &r)
	status, e := admin(ctx, r, "status")
	running := e == nil && status["server_id"] == r.ID
	upgrade := action == "upgrade"
	marker := filepath.Join(dir, "upgrade.json")
	if upgrade {
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return nil, fail()
		}
		var intended string
		err := tasks.ReadPrivate(marker, &intended)
		if err != nil && !errors.Is(err, os.ErrNotExist) || intended != "" && intended != build {
			return nil, fail()
		}
		if running && status["build"] == build {
			if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fail()
			}
			return tasks.Object{"changed": intended == build, "running": true}, nil
		}
		if !running {
			release, acquired, err := maintenance.TryLockExclusive(ctx, filepath.Join(dir, "serve.lock"))
			if err != nil || !acquired {
				return nil, fail()
			}
			release()
			if intended == "" {
				return tasks.Object{"changed": false}, nil
			}
		} else if intended == "" {
			if err := tasks.WritePrivate(marker, build); err != nil {
				return nil, storageFailure(err)
			}
		}
	}
	if action == "stop" {
		if !running {
			return tasks.Object{"stopped": false}, nil
		}
		if _, e = admin(ctx, r, "stop"); e != nil {
			return nil, fail()
		}
		return tasks.Object{"stopped": true}, nil
	}
	if running && (upgrade || !compatibleServer(status)) {
		if _, e = admin(ctx, r, "stop"); e != nil {
			return nil, fail()
		}
		waitCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		released, err := tasks.Lock(waitCtx, filepath.Join(dir, "serve.lock"))
		if err != nil {
			return nil, fail()
		}
		released()
		running = false
	}
	if !running {
		exe, e := os.Executable()
		if e != nil {
			return nil, fail()
		}
		cmd := exec.Command(exe, "__dashboard-serve", dir, data)
		if isolatedRoot != "" {
			cmd.Env = append(os.Environ(), "DEVTOOLS_ISOLATED_ROOT="+isolatedRoot)
		}

		if e = process.StartDetached(cmd); e != nil {
			return nil, fail()
		}
		exited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return nil, fail()
			case <-exited:
				// The detached server cannot report why it ended. A directory
				// that takes no new file is the reason it could not publish.
				if err := checkWritable(dir); err != nil {
					return nil, storageFailure(err)
				}
				exited = nil
			case <-time.After(50 * time.Millisecond):
			}
			if tasks.ReadPrivate(path, &r) == nil {
				if status, e = admin(ctx, r, "status"); e == nil && (!upgrade || status["build"] == build) {
					running = true
					break
				}
			}
		}
		if !running {
			return nil, fail()
		}
	}
	if upgrade {
		if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fail()
		}
		return tasks.Object{"changed": true, "running": true}, nil
	}
	link, e := admin(ctx, r, "link")
	if e != nil {
		return nil, fail()
	}
	return tasks.Object{"running": true, "server_id": r.ID, "initial_profile": profile, "url": r.Address + "/#token=" + link["token"].(string) + "&profile=" + profile}, nil
}

type Server struct {
	build         string
	cacheRoot     string
	collection    func(context.Context, string, string, string, map[string][]string) (map[string]any, *protocol.Error)
	resolveAction protocol.ActionResolver
	docker        func(context.Context, string) (any, *protocol.Error)
	mu            sync.Mutex
	registry      Registry
	data          string
	cache         string
	boot          map[string]time.Time
	sessions      map[string]time.Time
	stop          func()
	results       map[string]cachedQuery
	assetRoot     *os.Root
	guide         string
}

// loginCommand is what a user runs for a new login link.
func (s *Server) loginCommand() string {
	if s.guide == "" {
		return defaultCommand
	}
	return s.guide + " dashboard"
}

type cachedQuery struct {
	Stamp   string
	Expires time.Time
	Body    []byte
}

func Serve(ctx context.Context, dir, data string, contracts ...Contracts) error {
	return serve(ctx, dir, data, nil, nil, contracts...)
}

func serve(ctx context.Context, dir, data string, assetRoot *os.Root, ready func(*Server) error, contracts ...Contracts) error {
	lockCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	unlock, e := tasks.Lock(lockCtx, filepath.Join(dir, "serve.lock"))
	if e != nil {
		return e
	}
	defer unlock()
	listener, e := ports.ListenTCP(ctx, "tcp4", "127.0.0.1:0")
	if e != nil {
		return e
	}
	defer listener.Close()
	r := Registry{ID: tasks.ID(), Address: "http://" + listener.Addr().String(), Token: token()}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: time.Minute}
	s := &Server{registry: r, data: data, cache: filepath.Join(dir, "queries"), boot: map[string]time.Time{}, sessions: map[string]time.Time{}, assetRoot: assetRoot}
	if dirs, err := paths.Current(); err == nil && filepath.Clean(dirs.Data) == filepath.Clean(filepath.Dir(data)) {
		s.cacheRoot = dirs.Cache
	}
	if len(contracts) > 0 {
		s.build = contracts[0].Build
		s.resolveAction = contracts[0].ResolveAction
		s.collection = contracts[0].Collection
		s.docker = contracts[0].Docker
		s.guide = contracts[0].Guide
	}
	s.stop = func() {
		go func() {
			ctx, c := context.WithTimeout(context.Background(), 2*time.Second)
			defer c()
			_ = server.Shutdown(ctx)
		}()
	}
	server.Handler = s
	if e = tasks.WritePrivate(filepath.Join(dir, "server.json"), r); e != nil {
		return e
	}
	defer os.Remove(filepath.Join(dir, "server.json"))
	if ready != nil {
		if err := ready(s); err != nil {
			return err
		}
	}
	go func() { <-ctx.Done(); s.stop() }()
	e = server.Serve(listener)
	if e == http.ErrServerClosed {
		return nil
	}
	return e
}
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serveOrigin(w, r, s.registry.Address)
}

// serveOrigin answers requests addressed to exactly origin.
func (s *Server) serveOrigin(w http.ResponseWriter, r *http.Request, origin string) {
	_, authority, _ := strings.Cut(origin, "://")
	if authority == "" || r.Host != authority || (r.Header.Get("Origin") != "" && r.Header.Get("Origin") != origin) {
		http.Error(w, "Forbidden", 403)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
	reply := func(v any) { w.Header().Set("Content-Type", "application/json"); _ = json.NewEncoder(w).Encode(v) }
	if r.URL.Path == "/admin" {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+s.registry.Token {
			http.Error(w, "Forbidden", 403)
			return
		}
		var v struct {
			Action string `json:"action"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&v) != nil {
			http.Error(w, "Invalid request", 400)
			return
		}
		switch v.Action {
		case "status":
			reply(tasks.Object{"server_id": s.registry.ID, "auth_protocol": authProtocol, "asset_version": assetVersion(), "task_protocol": tasks.ProjectionVersion, "build": s.build})
		case "link":
			s.mu.Lock()
			now := time.Now()
			for k, t := range s.boot {
				if now.After(t) {
					delete(s.boot, k)
				}
			}
			k := token()
			s.boot[k] = now.Add(5 * time.Minute)
			s.mu.Unlock()
			reply(tasks.Object{"token": k})
		case "stop":
			reply(tasks.Object{"stopped": true})
			s.stop()
		default:
			http.Error(w, "Invalid action", 400)
		}
		return
	}
	if r.URL.Path == "/session" {
		if r.Method != "POST" || r.Header.Get("Origin") != origin {
			http.Error(w, "Forbidden", 403)
			return
		}
		var v struct {
			Token string `json:"token"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&v) != nil {
			http.Error(w, "Invalid request", 400)
			return
		}
		s.mu.Lock()
		expires, ok := s.boot[v.Token]
		delete(s.boot, v.Token)
		if !ok || time.Now().After(expires) {
			s.mu.Unlock()
			http.Error(w, "Link expired. Run "+s.loginCommand()+" for a new link.", 401)
			return
		}
		k := token()
		s.sessions[k] = time.Now().Add(8 * time.Hour)
		s.mu.Unlock()
		reply(tasks.Object{"ok": true, "token": k})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		if r.Method != "GET" && !(r.Method == "POST" && r.URL.Path == "/api/actions") {
			http.Error(w, "Method not allowed", 405)
			return
		}
		header := r.Header.Get("Authorization")
		credential, hasBearer := strings.CutPrefix(header, "Bearer ")
		s.mu.Lock()
		valid := hasBearer && credential != "" && time.Now().Before(s.sessions[credential])
		if valid {
			s.sessions[credential] = time.Now().Add(8 * time.Hour)
		}
		for k, t := range s.sessions {
			if time.Now().After(t) {
				delete(s.sessions, k)
			}
		}
		s.mu.Unlock()
		if !valid {
			http.Error(w, "Session expired. Run "+s.loginCommand()+" for a new link.", 401)
			return
		}
		if r.URL.Path == "/api/actions" {
			if r.Method != "POST" {
				http.Error(w, "Method not allowed", 405)
				return
			}
			if r.Header.Get("Origin") != origin {
				http.Error(w, "Forbidden", 403)
				return
			}
			s.action(w, r)
			return
		}
		if r.URL.Path == "/api/vault" {
			if r.URL.RawQuery != "" {
				s.apiError(w, protocol.NewError("invalid_argument", "Vault status has no query inputs.", 2, nil))
				return
			}
			status, e := vault.InspectSession(r.Context(), filepath.Join(filepath.Dir(s.data), "vault"))
			if e != nil {
				s.apiError(w, values.VaultError(r.Context(), e))
				return
			}
			reply(status)
			return
		}
		var profileName string
		profileNames := sync.OnceValue(func() profilekey.Registry {
			registry, _ := profilekey.ReadRegistry(filepath.Dir(s.data))
			return registry
		})
		if query := r.URL.Query(); query.Get("profile") != "" {
			profile, failure := profilekey.ResolveName(filepath.Dir(s.data), query.Get("profile"))
			if failure != nil {
				s.apiError(w, failure)
				return
			}
			profileName = profile.Name
			if profile.Storage != query.Get("profile") {
				r = r.Clone(r.Context())
				query.Set("profile", profile.Storage)
				r.URL.RawQuery = query.Encode()
			}
		}
		if r.URL.Path == "/api/values" {
			q := r.URL.Query()
			store := s.valueStore(q.Get("profile"))
			if q.Has("key") || q.Has("target-env") || q.Has("bundle") {
				target, e := store.InspectTarget(r.Context(), q.Get("env"), q.Get("key"), q.Get("target-env"), q.Get("bundle"))
				if e != nil {
					s.apiError(w, e)
					return
				}
				if target.EditToken == "" {
					s.invalidAction(w)
					return
				}
				reply(map[string]any{"profile": profileName, "edit_token": target.EditToken, "exists": target.TargetExists, "integrity_verified": false})
				return
			}
			result, e := store.Inspect(r.Context(), q.Get("env"))
			if e != nil {
				s.apiError(w, e)
				return
			}
			if profileName != "" {
				result.Profile = profileName
			}
			reply(result)
			return
		}
		if r.URL.Path == "/api/processes" {
			profile := r.URL.Query().Get("profile")
			manager := services.Store{Data: filepath.Dir(s.data)}
			var collection map[string]any
			var e *protocol.Error
			if s.collection != nil {
				collection, e = s.collection(r.Context(), "process list", filepath.Dir(s.data), s.cache, r.URL.Query())
			} else {
				rows, condition := manager.Navigation(r.Context(), services.NavigationSelection{Profile: profile, Mode: r.URL.Query().Get("mode")}, nil)
				for i := range rows {
					rows[i].Profile = profileNames().Resolve(rows[i].Profile).Name
				}
				collection = map[string]any{"items": rows}
				e = condition
			}
			if e != nil {
				s.apiError(w, e)
				return
			}
			st, e := (ports.Store{Directory: filepath.Join(filepath.Dir(s.data), "ports")}).Read()
			if e != nil {
				s.apiError(w, e)
				return
			}
			instances := []ports.Instance{}
			for _, i := range st.Instances {
				if i.Profile == profile {
					i.Profile = profileNames().Resolve(i.Profile).Name
					instances = append(instances, i)
				}
			}
			collection["instances"] = instances
			if s.docker != nil {
				// An unreachable control service leaves the rest of the page
				// readable and says why the records are missing.
				if records, e := s.docker(r.Context(), profile); e != nil {
					collection["docker_error"] = e
				} else {
					collection["docker"] = records
				}
			}
			reply(collection)
			return
		}
		if r.URL.Path == "/api/process" {
			manager := services.Store{Data: filepath.Dir(s.data)}
			item, condition := manager.Status(r.Context(), r.URL.Query().Get("id"))
			if condition != nil {
				s.apiError(w, condition)
				return
			}
			if item.Profile != r.URL.Query().Get("profile") {
				s.invalidAction(w)
				return
			}
			values := manager.InspectRecordValues(r.Context(), item)
			item.Profile = profileName
			reply(map[string]any{"item": item, "values": values})
			return
		}
		if r.URL.Path == "/api/network" {
			result, e := s.networkView(r.Context(), r.URL.Query().Get("profile"))
			if e != nil {
				s.apiError(w, e)
				return
			}
			reply(result)
			return
		}
		if r.URL.Path == "/api/project" {
			st, e := (ports.Store{Directory: filepath.Join(filepath.Dir(s.data), "ports")}).Read()
			if e != nil {
				s.apiError(w, e)
				return
			}
			i := st.Find(r.URL.Query().Get("profile"), "id:"+r.URL.Query().Get("instance"), "")
			if i == nil {
				s.invalidAction(w)
				return
			}
			p, e := profilekey.ResolveProject(filepath.Dir(s.data), i.Directory, "")
			if e != nil {
				s.apiError(w, e)
				return
			}
			if p.Root != i.Directory || p.Profile != i.Profile {
				s.invalidAction(w)
				return
			}
			commands := []map[string]any{}
			names := []string{}
			for name := range p.Commands {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				c := p.Commands[name]
				item := map[string]any{"name": name, "env": c.Env, "inject": c.Inject, "serve": c.Serve, "mode": c.Mode()}
				if c.Docker() {
					// A dashboard on the host never operates Docker. The browser has
					// no working directory, so name the checkout; inside the
					// devtools service that path is not one the host knows.
					guide := s.guide
					if guide == "" {
						guide = "docker compose --project-directory " + guidanceWord(p.Root) + " exec devtools dvt"
					}
					item["guidance"] = guide + " project up " + guidanceWord(name)
				}
				commands = append(commands, item)
			}
			assignments := []ports.Assignment{}
			for _, a := range st.Assignments {
				if a.ID == i.ID {
					a.Profile = profileNames().Resolve(a.Profile).Name
					assignments = append(assignments, a)
				}
			}
			instance := *i
			instance.Profile = profileName
			reply(map[string]any{"instance": instance, "commands": commands, "ports": assignments})
			return
		}
		if r.URL.Path == "/api/cleanup-preview" {
			result, e := s.cleanupEngine().Preview(r.Context(), r.URL.Query().Get("profile"))
			if e != nil {
				s.apiError(w, e)
				return
			}
			for i := range result.Items {
				result.Items[i].Profile = profileNames().Resolve(result.Items[i].Profile).Name
			}
			reply(result)
			return
		}
		if r.URL.Path == "/api/archives" {
			items, e := s.cleanupEngine().Archives()
			if e != nil {
				s.apiError(w, e)
				return
			}
			profile := r.URL.Query().Get("profile")
			visible := items[:0]
			for _, item := range items {
				if profile == "" || item.Profile == "" || item.Profile == profile {
					item.Profile = profileNames().Resolve(item.Profile).Name
					visible = append(visible, item)
				}
			}
			reply(map[string]any{"items": visible})
			return
		}
		if r.URL.Path == "/api/process-logs" {
			manager := services.Store{Data: filepath.Dir(s.data)}
			id := r.URL.Query().Get("id")
			record, e := manager.Status(r.Context(), id)
			if e != nil {
				s.apiError(w, e)
				return
			}
			if record.Profile != r.URL.Query().Get("profile") {
				s.invalidAction(w)
				return
			}
			content, e := manager.Logs(r.Context(), id)
			if e != nil {
				s.apiError(w, e)
				return
			}
			reply(map[string]string{"content": content})
			return
		}
		store := tasks.Store{Directory: s.data, Profile: r.URL.Query().Get("profile"), Cache: s.cache}
		if r.URL.Path == "/api/profiles" {
			profiles, e := (profilecatalog.Catalog{Data: filepath.Dir(s.data)}).Names(r.Context())
			if e != nil {
				s.apiError(w, e)
				return
			}
			result := tasks.Object{"profiles": profiles}
			if profileName != "" {
				result["profile"] = profileName
			}
			reply(result)
			return
		}
		if r.URL.Path != "/api/query" {
			http.NotFound(w, r)
			return
		}
		command := r.URL.Query().Get("command")
		allowed := map[string]bool{"workstream list": true, "workstream tree": true, "workstream context": true, "workstream impact": true, "workstream plan show": true, "workstream check": true, "impact": true, "list": true, "tree": true, "context": true, "history": true, "validation list": true, "validation show": true}
		if !allowed[command] {
			http.Error(w, "Unknown query", 400)
			return
		}
		opts := map[string]string{}
		for _, k := range []string{"workstream", "cursor", "limit", "depth", "direction", "state", "scope", "completion", "at-revision", "query", "kind", "owner", "run", "since", "until", "time-field", "sort"} {
			if value := r.URL.Query().Get(k); value != "" {
				opts[k] = value
			}
		}
		key := r.URL.Query().Encode()
		signature, stampErr := store.CacheStamp(r.Context())
		if stampErr != nil {
			s.apiError(w, stampErr)
			return
		}
		s.mu.Lock()
		cached, found := s.results[key]
		if found && opts["cursor"] == "" && signature != "" && cached.Stamp == signature && time.Now().Before(cached.Expires) {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(cached.Body)
			return
		}
		s.mu.Unlock()
		result, err := store.Query(r.Context(), tasks.Query{Command: command, Target: r.URL.Query().Get("id"), Options: opts, ListOptions: map[string][]string{"state": r.URL.Query()["state"]}})
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			reply(tasks.Object{"error": err})
			return
		}
		if opts["cursor"] != "" {
			reply(result)
			return
		}
		body, _ := json.Marshal(result)
		s.mu.Lock()
		if s.results == nil {
			s.results = map[string]cachedQuery{}
		}
		now := time.Now()
		for k, v := range s.results {
			if now.After(v.Expires) {
				delete(s.results, k)
			}
		}
		if len(s.results) >= 128 {
			s.results = map[string]cachedQuery{}
		}
		s.results[key] = cachedQuery{Stamp: signature, Expires: now.Add(retention.QuerySnapshotTTL), Body: body}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
		return
	}
	if r.Method != "GET" {
		http.Error(w, "Method not allowed", 405)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	if strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	var b []byte
	var e error
	if s.assetRoot != nil {
		switch filepath.Ext(name) {
		case ".html", ".js", ".css", ".svg", ".json":
			b, e = s.assetRoot.ReadFile(name)
		default:
			http.NotFound(w, r)
			return
		}
	} else {
		b, e = assets.ReadFile("assets/" + name)
	}
	if e != nil {
		http.NotFound(w, r)
		return
	}
	if name == "index.html" {
		b = bytes.Replace(b, []byte(`content="`+defaultCommand+`"`), []byte(`content="`+html.EscapeString(s.loginCommand())+`"`), 1)
	}
	switch filepath.Ext(name) {
	case ".js":
		w.Header().Set("Content-Type", "text/javascript")
	case ".css":
		w.Header().Set("Content-Type", "text/css")
	case ".html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case ".svg":
		w.Header().Set("Content-Type", "image/svg+xml")
	}
	_, _ = w.Write(b)
}

// guidanceWord quotes a word for display only when a shell would split it.
// Both POSIX shells and PowerShell take single quotes; they differ only in how
// a quote inside the word is written.
func guidanceWord(word string) string {
	// A backslash separates Windows paths but escapes in POSIX shells.
	safe, inner := "._-/:", `'\''`
	if runtime.GOOS == "windows" {
		safe, inner = safe+`\`, "''"
	}
	if word != "" && strings.IndexFunc(word, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(safe, r))
	}) < 0 {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", inner) + "'"
}
