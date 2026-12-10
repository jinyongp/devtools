package dashboard

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/tasks"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQueryCacheInvalidatesOnMutation(t *testing.T) {
	store := tasks.Store{Directory: filepath.Join(privateTempDir(t), "tasks"), Profile: "test"}
	add := func(title string) {
		_, e := store.Execute(context.Background(), tasks.Request{Action: "task.add", Body: tasks.Object{"title": title}, Options: map[string]string{"request-id": tasks.ID()}})
		if e != nil {
			t.Fatal(e)
		}
	}
	s := &Server{registry: Registry{Address: "http://127.0.0.1:1234"}, data: store.Directory, sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)}}
	read := func() map[string]any {
		req := httptest.NewRequest("GET", s.registry.Address+"/api/query?profile=test&command=list", nil)
		req.Header.Set("Authorization", "Bearer session")
		out := httptest.NewRecorder()
		s.ServeHTTP(out, req)
		if out.Code != 200 {
			t.Fatal(out.Code, out.Body)
		}
		var body map[string]any
		if e := json.Unmarshal(out.Body.Bytes(), &body); e != nil {
			t.Fatal(e)
		}
		return body
	}
	add("One")
	first := read()
	_ = read()
	add("Two")
	next := read()
	if first["revision"] == next["revision"] || len(next["items"].([]any)) != 2 {
		t.Fatal("stale cached projection")
	}
}

func TestQueryErrorUsesJSONContentType(t *testing.T) {
	s := &Server{registry: Registry{Address: "http://127.0.0.1:1234"}, data: filepath.Join(privateTempDir(t), "tasks"), sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)}}
	id := tasks.ID()
	req := httptest.NewRequest("GET", s.registry.Address+"/api/query?profile=test&command=context&id="+id, nil)
	req.Header.Set("Authorization", "Bearer session")
	out := httptest.NewRecorder()
	s.ServeHTTP(out, req)
	if out.Code != 400 {
		t.Fatalf("query status = %d body=%s", out.Code, out.Body.String())
	}
	if got := out.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("query error content type = %q", got)
	}
	var body struct {
		Error *tasks.Object `json:"error"`
	}
	if err := json.Unmarshal(out.Body.Bytes(), &body); err != nil || body.Error == nil || (*body.Error)["code"] != "not_found" {
		t.Fatalf("query error body = %s err=%v", out.Body.String(), err)
	}
}

func TestProcessesIncludeDockerRecords(t *testing.T) {
	root := privateTempDir(t)
	records := map[string]any{"services": []map[string]any{{"command": "api", "state": "removed_outside"}}}
	var failure *protocol.Error
	s := &Server{registry: Registry{Address: "http://127.0.0.1:1234"}, data: filepath.Join(root, "tasks"), sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)},
		docker: func(_ context.Context, profile string) (any, *protocol.Error) {
			if failure != nil {
				return nil, failure
			}
			// The control service keeps records per profile: the page's profile
			// selects them.
			if profile != "test" {
				return nil, protocol.NewError("invalid_request", "profile "+profile, 3, nil)
			}
			return records, nil
		}}
	read := func() map[string]any {
		req := httptest.NewRequest("GET", s.registry.Address+"/api/processes?profile=test", nil)
		req.Header.Set("Authorization", "Bearer session")
		out := httptest.NewRecorder()
		s.ServeHTTP(out, req)
		if out.Code != 200 {
			t.Fatal(out.Code, out.Body)
		}
		var response map[string]any
		if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	got, _ := json.Marshal(read()["docker"])
	if want, _ := json.Marshal(records); string(got) != string(want) {
		t.Fatalf("docker records %s, want %s", got, want)
	}
	// An unreachable control service still leaves the page and its reason.
	failure = protocol.NewError("docker_control_unavailable", "The docker-control service is not answering.", 3, nil)
	response := read()
	if response["docker"] != nil || response["items"] == nil || response["docker_error"].(map[string]any)["code"] != "docker_control_unavailable" {
		t.Fatalf("unreachable control: %v", response)
	}
}

func TestProfilesEndpointIncludesPassiveProcessProfiles(t *testing.T) {
	root := privateTempDir(t)
	id := tasks.ID()
	processDirectory := filepath.Join(root, "processes", id)
	if err := tasks.PrivateDir(processDirectory); err != nil {
		t.Fatal(err)
	}
	record := services.Record{ID: id, Profile: "process-only", Directory: filepath.Join(root, "project")}
	if err := (services.Store{Data: root}).RestoreRecord(t.Context(), record); err != nil {
		t.Fatal(err)
	}

	s := &Server{registry: Registry{Address: "http://127.0.0.1:1234"}, data: filepath.Join(root, "tasks"), sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)}}
	req := httptest.NewRequest("GET", s.registry.Address+"/api/profiles", nil)
	req.Header.Set("Authorization", "Bearer session")
	out := httptest.NewRecorder()
	s.ServeHTTP(out, req)
	if out.Code != 200 {
		t.Fatal(out.Code, out.Body)
	}
	var response struct {
		Profiles []string `json:"profiles"`
	}
	if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Profiles) != 1 || response.Profiles[0] != "process-only" {
		t.Fatalf("unexpected profiles: %#v", response.Profiles)
	}
}

func TestPinnedBundle(t *testing.T) {
	var manifest map[string]struct {
		Version string         `json:"version"`
		SHA     string         `json:"sha256"`
		Peers   map[string]any `json:"peerDependencies"`
	}
	raw, e := assets.ReadFile("assets/dependencies.json")
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(raw, &manifest); e != nil {
		t.Fatal(e)
	}
	bundle, e := assets.ReadFile("assets/d3.min.js")
	if e != nil {
		t.Fatal(e)
	}
	d3 := manifest["d3"]
	if d3.Version != "7.9.2" || len(d3.Peers) != 0 || fmt.Sprintf("%x", sha256.Sum256(bundle)) != d3.SHA {
		t.Fatal("bundle differs from exact dependency manifest")
	}
}

func TestSessionAndReadBoundary(t *testing.T) {
	s := &Server{registry: Registry{ID: "test", Address: "http://127.0.0.1:1234", Token: token()}, data: privateTempDir(t), boot: map[string]time.Time{}, sessions: map[string]time.Time{}, stop: func() {}}
	invoke := func(method, path, body, origin, host string, credential string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, s.registry.Address+path, strings.NewReader(body))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if host != "" {
			req.Host = host
		}
		if credential != "" {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
		out := httptest.NewRecorder()
		s.ServeHTTP(out, req)
		return out
	}
	if r := invoke("GET", "/api/profiles", "", "", "", ""); r.Code != 401 {
		t.Fatal(r.Code)
	}
	key := token()
	s.boot[key] = time.Now().Add(time.Minute)
	body, _ := json.Marshal(map[string]string{"token": key})
	r := invoke("POST", "/session", string(body), s.registry.Address, "", "")
	if r.Code != 200 {
		t.Fatal(r.Code, r.Body)
	}
	if len(r.Result().Cookies()) != 0 {
		t.Fatal("session must not use ambient cookies")
	}
	var session struct {
		Token string `json:"token"`
	}
	if e := json.Unmarshal(r.Body.Bytes(), &session); e != nil || session.Token == "" {
		t.Fatal("missing bearer session")
	}
	credential := session.Token
	for _, supplied := range []string{credential, s.registry.Token} {
		req := httptest.NewRequest("GET", s.registry.Address+"/api/profiles", nil)
		req.AddCookie(&http.Cookie{Name: "devtools_session", Value: supplied})
		out := httptest.NewRecorder()
		s.ServeHTTP(out, req)
		if out.Code != 401 {
			t.Fatal("cookie authorized API")
		}
	}
	if r = invoke("POST", "/session", string(body), s.registry.Address, "", ""); r.Code != 401 {
		t.Fatal("bootstrap reused")
	}
	if r = invoke("GET", "/api/profiles", "", "", "", credential); r.Code != 200 {
		t.Fatal(r.Code, r.Body)
	}
	if r = invoke("GET", "/api/profiles", "", "https://other.example", "", credential); r.Code != 403 {
		t.Fatal("cross-origin allowed")
	}
	if r = invoke("GET", "/api/profiles", "", "", "other.example", credential); r.Code != 403 {
		t.Fatal("host allowed")
	}
	if r = invoke("POST", "/api/query", "{}", s.registry.Address, "", credential); r.Code != 405 {
		t.Fatal("mutation allowed")
	}
	if r = invoke("POST", "/admin", `{"action":"stop"}`, "", "", credential); r.Code != 403 {
		t.Fatal("browser administration")
	}
	s.sessions[credential] = time.Now().Add(-time.Second)
	if r = invoke("GET", "/api/profiles", "", "", "", credential); r.Code != 401 {
		t.Fatal("expired session")
	}
	if r = invoke("GET", "/d3.min.js", "", "", "", ""); r.Code != 200 || !strings.Contains(r.Body.String(), "v7.9.2") {
		t.Fatal("embedded D3 missing")
	}
}
