package dockerctl

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

func TestHostPath(t *testing.T) {
	for _, tc := range []struct{ checkout, name, want string }{
		{"/home/me/shop", "data/pg", "/home/me/shop/data/pg"},
		{"/home/me/shop", ".", "/home/me/shop"},
		{`C:\Users\me\shop`, "data/pg", `C:\Users\me\shop\data\pg`},
		{`C:\`, "data", `C:\data`},
		{`\\wsl$\u\shop`, "data", `\\wsl$\u\shop\data`},
		{`/home/me/a\b`, "data", `/home/me/a\b/data`},
	} {
		if got := hostPath(tc.checkout, tc.name); got != tc.want {
			t.Errorf("%s + %s = %s, want %s", tc.checkout, tc.name, got, tc.want)
		}
	}
	for inspect, want := range map[string]string{
		`{"HostConfig":{"Mounts":[{"Type":"bind","Source":"/Users/me/shop","Target":"/workspace"}]},"Mounts":[{"Type":"bind","Source":"/host_mnt/Users/me/shop","Destination":"/workspace"}]}`: "/Users/me/shop",
		`{"HostConfig":{"Binds":["/s:/run/docker.sock","C:\\Users\\me\\shop:/workspace:ro"]}}`:                                                                                                 `C:\Users\me\shop`,
		`{"HostConfig":{"Binds":["/x:/workspace2"]},"Mounts":[{"Type":"bind","Source":"/y","Destination":"/workspace"}]}`:                                                                      "/y",
		`{"Mounts":[{"Type":"volume","Source":"/var/lib/x","Destination":"/workspace"}]}`:                                                                                                      "",
	} {
		var ctr dockerengine.Container
		if err := json.Unmarshal([]byte(inspect), &ctr); err != nil {
			t.Fatal(err)
		}
		if got := ctr.BindSource("/workspace"); got != want {
			t.Errorf("source %q, want %q in %s", got, want, inspect)
		}
	}
}

// Every profile of a checkout shares a bound folder, so what one recorded
// about the database in it holds only until another profile runs on it.
func TestAnotherProfileMakesTheFolderPasswordUnknown(t *testing.T) {
	workspace, base := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "pg", "18"), 0o755); err != nil {
		t.Fatal(err)
	}
	a, b := Store{Base: base, Root: filepath.Join(base, "profiles", "a")}, Store{Base: base, Root: filepath.Join(base, "profiles", "b")}
	c := &Controller{Workspace: workspace, Store: a}
	v := dockerspec.Volume{Type: "bind", Path: "pg", Target: "/data"}
	at := time.Now().Add(-time.Hour)
	ran := func(s Store, minutes int) {
		t.Helper()
		started := at.Add(time.Duration(minutes) * time.Minute)
		if err := s.SaveExecution(Execution{ID: request(), Service: "db", Command: "db", Volumes: map[string]string{"./pg": "./pg"}, StartedAt: &started}); err != nil {
			t.Fatal(err)
		}
	}
	known := func() bool {
		t.Helper()
		state := ProjectState{DBAuth: map[string]DBAuthRecord{"db": {Volume: "./pg", Initialized: "v@1"}}}
		e := Execution{ID: request(), Service: "db", Volumes: map[string]string{}}
		if held, err := c.folder(t.Context(), &state, &e, v); err != nil || held != nil || len(e.Empty) != 0 {
			t.Fatalf("%v %+v %v", err, held, e.Empty)
		}
		_, ok := state.DBAuth["db"]
		return ok
	}
	ran(b, 0)
	ran(a, 1)
	if !known() {
		t.Fatal("the record of the profile that ran last was dropped")
	}
	ran(b, 2)
	if known() {
		t.Fatal("the record outlived another profile's use of the folder")
	}
	// A folder kept in Git by a placeholder holds no database.
	if err := os.Mkdir(filepath.Join(workspace, "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "new", ".gitkeep"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e := Execution{ID: request(), Service: "db", Volumes: map[string]string{}}
	if _, err := c.folder(t.Context(), &ProjectState{}, &e, dockerspec.Volume{Type: "bind", Path: "new", Target: "/data"}); err != nil || len(e.Empty) != 1 {
		t.Fatalf("%v %v", err, e.Empty)
	}
	// A request prepared again looks at the folder again.
	e.Phase = PhasePreparing
	if !c.pin(&e, Prepared{Specs: map[string]dockerspec.Spec{"db": {Service: "db"}}}, Request{}) || len(e.Empty) != 0 {
		t.Fatalf("still marked empty: %v", e.Empty)
	}
}

// present is an engine that has only the containers it names.
type present struct {
	Engine
	ids []string
}

func (p present) InspectContainer(_ context.Context, id string) (dockerengine.Container, error) {
	if contains(p.ids, id) {
		return dockerengine.Container{ID: id}, nil
	}
	return dockerengine.Container{}, &dockerengine.Error{Status: 404}
}

// A folder is not mounted while a container that an earlier Compose file
// started could turn it into a link, whichever profile started that one.
func TestAWritableMountHoldsWhatItCanReplace(t *testing.T) {
	workspace, base := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "data", "pg"), 0o755); err != nil {
		t.Fatal(err)
	}
	a, b := Store{Base: base, Root: filepath.Join(base, "profiles", "a")}, Store{Base: base, Root: filepath.Join(base, "profiles", "b")}
	outer, inner := dockerspec.Volume{Type: "bind", Path: "data", Target: "/data"}, dockerspec.Volume{Type: "bind", Path: "data/pg", Target: "/pg"}
	runs := func(s Store, container string, v dockerspec.Volume) string {
		t.Helper()
		e := Execution{ID: request(), Service: "db", Command: "db", ContainerID: container, Phase: PhaseRunning, Spec: dockerspec.Spec{Volumes: []dockerspec.Volume{v}}}
		if err := s.SaveExecution(e); err != nil {
			t.Fatal(err)
		}
		return e.ID
	}
	start := func(s Store, previous string, v dockerspec.Volume, ids ...string) *Item {
		t.Helper()
		c := &Controller{Workspace: workspace, Store: s, Engine: present{ids: ids}}
		held, err := c.folder(t.Context(), &ProjectState{}, &Execution{ID: request(), Service: "db", PreviousID: previous, Volumes: map[string]string{}}, v)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	id := runs(a, strings.Repeat("a", 64), inner)
	if start(a, "", outer) == nil {
		t.Fatal("a writable folder above another service's mount started")
	}
	// Its own predecessor stops first, so a service can widen its mount but
	// not narrow it below a folder that one writes.
	if held := start(a, id, outer); held != nil {
		t.Fatalf("widened: %+v", held)
	}
	id = runs(b, strings.Repeat("b", 64), outer)
	if start(b, id, inner) == nil {
		t.Fatal("a mount below the predecessor's writable folder started")
	}
	held := start(a, "", inner, strings.Repeat("b", 64))
	if held == nil || held.Status != StatusHeld || held.Next[len(held.Next)-1] != strings.Repeat("b", 64) {
		t.Fatalf("another profile's writable folder: %+v", held)
	}
	// Removed on the engine, though that profile has not looked yet.
	if held := start(a, "", inner); held != nil {
		t.Fatalf("after its removal: %+v", held)
	}
}

// Bound project folders are mounted from the host path the engine shows for
// the control service, and what a service writes there outlives it.
func TestBoundFoldersKeepWhatServicesWrite(t *testing.T) {
	f := newFixture(t)
	if err := os.MkdirAll(filepath.Join(f.workspace, "store"), 0o777); err != nil {
		t.Fatal(err)
	}
	s := f.specs["db"]
	s.Service, s.Labels = "store", dockerspec.ComposeLabels(f.project, "store", "hash-store")
	s.Ready = &dockerspec.Healthcheck{Test: []string{"CMD", "test", "-f", "/tmp/ready"}, Interval: "1s", Timeout: "1s", Retries: 5}
	s.Volumes = []dockerspec.Volume{
		{Type: "bind", Path: "store", Create: true, Target: "/store"},
		{Type: "bind", Path: "app/index.html", Target: "/conf/index.html", ReadOnly: true},
		{Type: "bind", Path: "made", Create: true, Target: "/made"},
	}
	s.Cmd = []string{"sh", "-c", `echo start >> /store/log; echo x 2>/dev/null > /conf/index.html || touch /tmp/ready; exec sleep 3600`}
	f.specs["store"] = s

	// Nothing shows where the checkout is on the host yet.
	if _, err := f.apply("up", []string{"store"}, request()); err == nil || !strings.Contains(err.Error(), "does not show which host folder docker-control mounts") {
		t.Fatalf("without a control service: %v", err)
	}
	docker(t, "run", "-d", "--label", dockerspec.LabelProject+"="+f.project, "--label", dockerspec.LabelService+"="+ControlService, "--mount", "type=bind,source="+f.workspace+",target="+f.workspace+",readonly", testImage, "sleep", "300")

	first := f.must("up", []string{"store"}, request())
	if statuses(first) != "store=started" {
		t.Fatalf("%+v", first.Items)
	}
	if got := f.service(f.status(), "store").Volumes; strings.Join(got, " ") != "./app/index.html ./made ./store" {
		t.Fatalf("status names %v", got)
	}
	if info, err := os.Stat(filepath.Join(f.workspace, "made")); err != nil || !info.IsDir() {
		t.Fatalf("missing folder was not created: %v", err)
	}
	s.Env = map[string]string{"CHANGED": "1"}
	f.specs["store"] = s
	if r := f.must("up", []string{"store"}, request()); statuses(r) != "store=replaced" {
		t.Fatalf("%+v", r.Items)
	}
	if log := f.read("store/log"); log != "start\nstart\n" {
		t.Fatalf("log %q", log)
	}
	if page := f.read("app/index.html"); page != "one" {
		t.Fatalf("a read-only file changed: %q", page)
	}

	// A path that must exist is explained, and the running one stays.
	s.Volumes = append(s.Volumes, dockerspec.Volume{Type: "bind", Path: "absent", Target: "/absent"})
	f.specs["store"] = s
	r := f.must("up", []string{"store"}, request())
	if statuses(r) != "store=failed" || !strings.Contains(r.Items[0].Reason, "./absent does not exist in the project directory") {
		t.Fatalf("%+v", r.Items)
	}
	if got := f.service(f.status(), "store"); got.State != "running" {
		t.Fatalf("the running service: %+v", got)
	}

	// The running one could still turn a path in its folder into a link.
	if err := os.Mkdir(filepath.Join(f.workspace, "store", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	inner := f.add("inner", "sleep", "3600")
	inner.Volumes = []dockerspec.Volume{{Type: "bind", Path: "store/sub", Target: "/sub", ReadOnly: true}}
	f.specs["inner"] = inner
	r = f.must("up", []string{"inner"}, request())
	if statuses(r) != "inner=held" || !strings.Contains(r.Items[0].Reason, "of store still mounts ./store") || strings.Join(r.Items[0].Next, " ") != strings.Join(f.c.guide("project", "down", "store"), " ") {
		t.Fatalf("%+v", r.Items)
	}
	f.must("down", []string{"store"}, request())
	if log := f.read("store/log"); log != "start\nstart\n" {
		t.Fatalf("log after down %q", log)
	}
	if r = f.must("up", []string{"inner"}, request()); statuses(r) != "inner=started" {
		t.Fatalf("after the guided down: %+v", r.Items)
	}

	f.must("down", []string{"inner"}, request())

	// A folder mounted in a watched one is left out of the copy, even when
	// its service keeps this process from reading it.
	if err := os.Mkdir(filepath.Join(f.workspace, "app", "uploads"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("app/uploads/kept", "host")
	watched := f.add("watched", "sleep", "3600")
	watched.Volumes = []dockerspec.Volume{{Type: "bind", Path: "app/uploads", Target: "/srv/app/uploads"}}
	watched.Sync = []dockerspec.Sync{{Path: "app", Target: "/srv/app", Action: "sync", Ignore: []string{"uploads/"}}}
	f.specs["watched"] = watched
	r = f.must("up", []string{"watched"}, request())
	if statuses(r) != "watched=started" {
		t.Fatalf("%+v", r.Items)
	}
	if got := docker(t, "exec", r.Items[0].ContainerID, "cat", "/srv/app/index.html", "/srv/app/uploads/kept"); got != "onehost" {
		t.Fatalf("watched and mounted: %q", got)
	}
	docker(t, "exec", r.Items[0].ContainerID, "chmod", "0", "/srv/app/uploads")
	r = f.must("up", []string{"watched"}, request())
	docker(t, "exec", r.Items[0].ContainerID, "chmod", "755", "/srv/app/uploads")
	if statuses(r) != "watched=replaced" {
		t.Fatalf("with a folder closed to this process: %+v", r.Items)
	}
	f.must("down", []string{"watched"}, request())
	if os.Geteuid() != 0 {
		// A missing folder this process may not look for is not created.
		closed := filepath.Join(f.workspace, "closed")
		if err := os.Mkdir(closed, 0); err != nil {
			t.Fatal(err)
		}
		inner.Volumes = []dockerspec.Volume{{Type: "bind", Path: "closed/new", Create: true, Target: "/new"}}
		f.specs["inner"] = inner
		r = f.must("up", []string{"inner"}, request())
		if err := os.Chmod(closed, 0o755); err != nil {
			t.Fatal(err)
		}
		if statuses(r) != "inner=failed" || !strings.Contains(r.Items[0].Reason, "./closed/new does not exist, and Devtools may not look") {
			t.Fatalf("closed folder: %+v", r.Items)
		}
		if err := os.Mkdir(filepath.Join(closed, "new"), 0o755); err != nil {
			t.Fatal(err)
		}
		if r = f.must("up", []string{"inner"}, request()); statuses(r) != "inner=started" {
			t.Fatalf("after creating it: %+v", r.Items)
		}
	}

	// The checkout moved: nothing is made where it was.
	old := filepath.Join(t.TempDir(), "gone")
	f.c.Checkout = old
	s.Volumes = []dockerspec.Volume{{Type: "bind", Path: "store", Create: true, Target: "/store"}}
	f.specs["store"] = s
	r = f.must("up", []string{"store"}, request())
	if statuses(r) != "store=failed" || !strings.Contains(r.Items[0].Reason, "no longer where docker-control was created") || !strings.HasSuffix(strings.Join(r.Items[0].Next, " "), "--force-recreate docker-control") {
		t.Fatalf("moved checkout: %+v", r.Items)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("the old place: %v", err)
	}
}
