package dashboard

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/ca"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/profiles"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/tasks"
)

func TestNetworkViewRequiresSessionAndDoesNotInitializeState(t *testing.T) {
	root := filepath.Join(privateTempDir(t), "isolated")
	t.Setenv("DEVTOOLS_ISOLATED_ROOT", root)
	s := &Server{registry: Registry{Address: "http://127.0.0.1:1234"}, data: filepath.Join(root, "data", "tasks"), sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)}}
	read := func(auth bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", s.registry.Address+"/api/network?profile=app", nil)
		if auth {
			r.Header.Set("Authorization", "Bearer session")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if w := read(false); w.Code != 401 {
		t.Fatal(w.Code, w.Body)
	}
	if w := read(true); w.Code != 200 || !strings.Contains(w.Body.String(), `"isolated":true`) {
		t.Fatal(w.Code, w.Body)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("read initialized isolated state", err)
	}
	authority, _, e := (ca.Store{Data: filepath.Join(root, "data")}).Init(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	w := read(true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), authority.Fingerprint()) || strings.Contains(w.Body.String(), "PRIVATE KEY") || strings.Contains(w.Body.String(), "provider_owner") {
		t.Fatal(w.Code, w.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"trust", "hosts.apply", "setup", "teardown"} {
		if _, e := s.networkAction(context.Background(), networkRequest{Action: action, RequestID: "11111111-1111-4111-8111-111111111111"}); e == nil {
			t.Fatal("OS action accepted", action)
		}
	}
}

func TestDashboardUsesCurrentProfileForProjectProcessAndRoute(t *testing.T) {
	root := privateTempDir(t)
	projectDir := privateTempDir(t)
	config := "profile='old-app'\n[ports.web]\nport=45000\n[proxies.web]\nhost='web.localhost'\nport='web'\n"
	if err := os.WriteFile(filepath.Join(projectDir, "devtools.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var instance ports.Instance
	store := ports.Store{Directory: filepath.Join(root, "ports")}
	if e := store.Update(t.Context(), func(st *ports.State) (bool, *protocol.Error) {
		registered, e := st.Register("old-app", projectDir)
		if e != nil {
			return false, e
		}
		instance = *registered
		st.Assignments = append(st.Assignments, ports.Assignment{Instance: instance, Name: "web", Port: 45000})
		return true, nil
	}); e != nil {
		t.Fatal(e)
	}
	id := tasks.ID()
	if err := tasks.PrivateDir(filepath.Join(root, "processes", id)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record := services.Record{ID: id, Profile: instance.Profile, Directory: instance.Directory, Instance: instance.ID, Command: "web", State: "exited", EndedAt: &now}
	if err := (services.Store{Data: root}).RestoreRecord(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	if _, e := (profiles.Catalog{Data: root}).Rename(t.Context(), "old-app", "services"); e != nil {
		t.Fatal(e)
	}
	s := &Server{registry: Registry{Address: "http://127.0.0.1:1234"}, data: filepath.Join(root, "tasks"), sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)}}
	for _, endpoint := range []string{"processes?profile=old-app", "process?profile=old-app&id=" + id, "project?profile=old-app&instance=" + instance.ID, "network?profile=old-app"} {
		r := httptest.NewRequest("GET", s.registry.Address+"/api/"+endpoint, nil)
		r.Header.Set("Authorization", "Bearer session")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"profile":"services"`) || strings.Contains(w.Body.String(), `"profile":"old-app"`) {
			t.Fatalf("%s: %d %s", endpoint, w.Code, w.Body)
		}
	}
}
