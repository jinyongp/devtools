package dockerctl

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

const testImage = "busybox:1.37@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

// faulty performs engine calls and then loses the answer, as a dropped
// connection would.
type faulty struct {
	Engine
	loseCreate, loseStart, loseInspect, loseRemove, loseVolume atomic.Int32
	// fail* drop the connection before the call reaches the engine.
	failRemove, failVolume, failStart, failCreate atomic.Int32
	// cancelCreate cancels the request after the engine created the
	// container, as an interrupted controller would.
	cancelCreate atomic.Pointer[context.CancelFunc]
	// dieAfterStart, once a container was seen started, ends the request at
	// the controller's next clock read, as a controller that died would.
	dieAfterStart, dying atomic.Bool
	// loseAfterStart loses the answer of the first inspect that sees a
	// started container.
	loseAfterStart atomic.Bool
}

// errDied is what a controller that died in the middle of a request leaves.
var errDied = errors.New("the controller died")

func (f *faulty) RemoveContainer(ctx context.Context, id string) error {
	if lose(&f.failRemove) {
		return errLost
	}
	err := f.Engine.RemoveContainer(ctx, id)
	if err == nil && lose(&f.loseRemove) {
		return errLost
	}
	return err
}

func (f *faulty) CreateVolume(ctx context.Context, name string, labels map[string]string) (dockerengine.Volume, error) {
	if lose(&f.failVolume) {
		return dockerengine.Volume{}, errLost
	}
	v, err := f.Engine.CreateVolume(ctx, name, labels)
	if err == nil && lose(&f.loseVolume) {
		return dockerengine.Volume{}, errLost
	}
	return v, err
}

var errLost = errors.New("read unix ->/var/run/docker.sock: connection reset by peer")

func lose(n *atomic.Int32) bool { return n.Add(-1) >= 0 }

func (f *faulty) CreateContainer(ctx context.Context, name string, config dockerengine.ContainerConfig) (string, error) {
	if lose(&f.failCreate) {
		return "", errLost
	}
	id, err := f.Engine.CreateContainer(ctx, name, config)
	if err == nil && lose(&f.loseCreate) {
		return "", errLost
	}
	if cancel := f.cancelCreate.Swap(nil); err == nil && cancel != nil {
		(*cancel)()
		return "", ctx.Err()
	}
	return id, err
}

func (f *faulty) StartContainer(ctx context.Context, id string) error {
	if lose(&f.failStart) {
		return errLost
	}
	err := f.Engine.StartContainer(ctx, id)
	if err == nil && lose(&f.loseStart) {
		return errLost
	}
	return err
}

func (f *faulty) InspectContainer(ctx context.Context, id string) (dockerengine.Container, error) {
	if lose(&f.loseInspect) {
		return dockerengine.Container{}, errLost
	}
	ctr, err := f.Engine.InspectContainer(ctx, id)
	if err == nil && !ctr.Started().IsZero() && f.dieAfterStart.Swap(false) {
		f.dying.Store(true)
	}
	if err == nil && !ctr.Started().IsZero() && f.loseAfterStart.Swap(false) {
		return dockerengine.Container{}, errLost
	}
	return ctr, err
}

type fixture struct {
	t         *testing.T
	project   string
	network   string
	workspace string
	engine    *faulty
	c         *Controller
	specs     map[string]dockerspec.Spec
	// cancelNext interrupts the next request right after a create.
	cancelNext bool
	// prepareErr makes reading the project fail.
	prepareErr error
	// launcherVolume holds the launcher the test built.
	launcherVolume string
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the Engine integration runs on Linux")
	}
	if _, err := os.Stat("/var/run/docker.sock"); err != nil {
		t.Skip("no Docker engine socket")
	}
	docker(t, "pull", "--quiet", "--platform", "linux/"+runtime.GOARCH, testImage)
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	f := &fixture{t: t, project: "dvtctl-" + hex.EncodeToString(b), workspace: t.TempDir()}
	f.network = f.project + "_default"
	docker(t, "network", "create", "--label", "com.docker.compose.project="+f.project, f.network)
	t.Cleanup(f.cleanup)
	if err := os.MkdirAll(filepath.Join(f.workspace, "app", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("app/index.html", "one")
	f.write("app/sub/keep.txt", "keep")
	f.write("app/.index.html.swp", "editor")
	f.write("app/skip.log", "ignored")
	f.write("settings.txt", "first")
	f.engine = &faulty{Engine: dockerengine.New("/var/run/docker.sock")}
	f.c = &Controller{Engine: f.engine, Store: Store{Root: filepath.Join(t.TempDir(), "state")}, Project: f.project, EngineID: "engine-test", Workspace: f.workspace,
		Guide: []string{"docker", "compose", "-p", f.project, "exec", "devtools", "dvt"}, StopTimeout: time.Second, ReadyTimeout: 20 * time.Second}
	network := []dockerspec.Network{{Name: f.network}}
	base := func(service string, cmd ...string) dockerspec.Spec {
		return dockerspec.Spec{Project: f.project, Service: service, Image: dockerspec.Image{Ref: testImage}, Cmd: cmd, Networks: network, Labels: dockerspec.ComposeLabels(f.project, service, "hash-"+service)}
	}
	db := base("db", "sh", "-c", "touch /tmp/ready; exec sleep 3600")
	db.Ready = &dockerspec.Healthcheck{Test: []string{"CMD", "test", "-f", "/tmp/ready"}, Interval: "1s", Timeout: "1s", Retries: 2}
	db.Volumes = []dockerspec.Volume{{Type: "volume", Name: "data", Target: "/data"}}
	api := base("api", "sleep", "3600")
	api.Env = map[string]string{"GREETING": "hi"}
	api.DependsOn = []dockerspec.Dependency{{Service: "db", Condition: "service_healthy"}}
	api.Sync = []dockerspec.Sync{
		{Path: "app", Target: "/app", Action: "sync", Ignore: []string{"*.log"}},
		{Path: "settings.txt", Target: "/etc/app/settings.txt", Action: "sync"},
	}
	migrate := base("migrate", "sh", "-c", "ls /data; echo to-stderr >&2; exit 4")
	migrate.Volumes = []dockerspec.Volume{{Type: "volume", Name: "data", Target: "/data"}}
	migrate.DependsOn = []dockerspec.Dependency{{Service: "db", Condition: "service_healthy"}}
	f.specs = map[string]dockerspec.Spec{"db": db, "api": api, "migrate": migrate}
	return f
}

func (f *fixture) write(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.workspace, filepath.FromSlash(name)), []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) read(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.workspace, filepath.FromSlash(name)))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *fixture) cleanup() {
	ctx := context.Background()
	engine := dockerengine.New("/var/run/docker.sock")
	for _, labels := range []map[string]string{{dockerspec.OwnerProject: f.project}, {dockerspec.LabelProject: f.project}} {
		list, _ := engine.ListContainers(ctx, labels)
		for _, c := range list {
			_ = engine.RemoveContainer(ctx, c.ID)
		}
	}
	volumes, _ := engine.ListVolumes(ctx, map[string]string{dockerspec.OwnerProject: f.project})
	for _, v := range volumes {
		_ = engine.RemoveVolume(ctx, v.Name)
	}
	_ = exec.Command("docker", "network", "rm", f.network).Run()
}

func (f *fixture) prepare(ctx context.Context) (Prepared, error) {
	p := Prepared{Specs: map[string]dockerspec.Spec{}, Commands: map[string]string{}}
	if f.prepareErr != nil {
		return p, f.prepareErr
	}
	for service, spec := range f.specs {
		spec.Command = service
		p.Specs[service] = spec
		p.Commands[service] = service
	}
	return p, nil
}

func request() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (f *fixture) apply(op string, commands []string, id string, volumes ...string) (Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if f.cancelNext {
		f.cancelNext = false
		f.engine.cancelCreate.Store(&cancel)
	}
	return f.c.Apply(ctx, Request{Op: op, RequestID: id, Commands: commands, NewVolumes: volumes}, f.prepare)
}

func (f *fixture) must(op string, commands []string, id string, volumes ...string) Result {
	f.t.Helper()
	r, err := f.apply(op, commands, id, volumes...)
	if err != nil {
		f.t.Fatalf("%s %v: %v", op, commands, err)
	}
	return r
}

func statuses(r Result) string {
	var out []string
	for _, item := range r.Items {
		out = append(out, item.Service+"="+item.Status)
	}
	return strings.Join(out, ",")
}

// owned lists the containers carrying this project's Devtools labels.
func (f *fixture) owned(service string) []string {
	out := docker(f.t, "ps", "-a", "-q", "--no-trunc", "--filter", "label="+dockerspec.OwnerProject+"="+f.project, "--filter", "label="+dockerspec.OwnerService+"="+service)
	if out == "" {
		return nil
	}
	list := strings.Fields(out)
	sort.Strings(list)
	return list
}

func (f *fixture) status() Status {
	f.t.Helper()
	s, err := f.c.Status(context.Background(), []string{"api", "db", "migrate"})
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) service(s Status, name string) ServiceStatus {
	for _, item := range s.Services {
		if item.Service == name {
			return item
		}
	}
	f.t.Fatalf("no status for %s in %+v", name, s)
	return ServiceStatus{}
}

func TestDependencyOrderRetryAndLostAnswers(t *testing.T) {
	f := newFixture(t)
	id := request()
	f.engine.loseCreate.Store(1)
	f.engine.loseInspect.Store(1)
	// The engine creates db's container but the answer and the lookup by
	// name are both lost: the request stops on the engine condition.
	if _, err := f.apply("up", []string{"api"}, id); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("lost create: %v", err)
	}
	if got := f.owned("db"); len(got) != 1 {
		t.Fatalf("db containers after lost create: %v", got)
	}
	// The same request adopts the container it created and goes on; a lost
	// start answer is settled from the observed start time.
	f.engine.loseStart.Store(1)
	r := f.must("up", []string{"api"}, id)
	if statuses(r) != "db=started,api=started" || !r.Items[0].Dependency || r.Items[1].Dependency {
		t.Fatalf("first up: %+v", r)
	}
	if got := f.owned("db"); len(got) != 1 || got[0] != r.Items[0].ContainerID {
		t.Fatalf("db containers %v, want only %s", got, r.Items[0].ContainerID)
	}
	if got := f.owned("api"); len(got) != 1 {
		t.Fatalf("api containers %v", got)
	}
	again := f.must("up", []string{"api"}, id)
	if !again.Replayed || statuses(again) != statuses(r) || again.Items[1].ContainerID != r.Items[1].ContainerID {
		t.Fatalf("replay: %+v", again)
	}
	if _, err := f.apply("down", []string{"api"}, id); err == nil || !strings.Contains(err.Error(), "different request") {
		t.Fatalf("reused ID: %v", err)
	}
	api := r.Items[1].ContainerID
	files := docker(t, "exec", api, "sh", "-c", "find /app -type f | sort")
	if strings.Join(strings.Fields(files), " ") != "/app/index.html /app/sub/keep.txt" {
		t.Fatalf("copied sources: %q", files)
	}
	if owner := docker(t, "exec", api, "stat", "-c", "%u", "/app/index.html"); owner != "0" {
		t.Fatalf("source owner %s", owner)
	}
	labels := docker(t, "inspect", "-f", `{{index .Config.Labels "com.docker.compose.project"}} {{index .Config.Labels "com.docker.compose.oneoff"}} {{index .Config.Labels "com.docker.compose.container-number"}} {{(index .NetworkSettings.Networks "`+f.network+`").Aliases}}`, api)
	if labels != f.project+" False 1 [api]" {
		t.Fatalf("api labels and aliases: %q", labels)
	}
	s := f.status()
	if db := f.service(s, "db"); db.State != "running" || db.Health != "healthy" || len(db.Volumes) != 1 {
		t.Fatalf("db status %+v", db)
	}
	if len(s.Unrecorded) != 0 {
		t.Fatalf("unrecorded %+v", s.Unrecorded)
	}
}

func TestReadinessFailureHoldsDependents(t *testing.T) {
	f := newFixture(t)
	db := f.specs["db"]
	db.Ready = &dockerspec.Healthcheck{Test: []string{"CMD", "false"}, Interval: "1s", Timeout: "1s", Retries: 1}
	f.specs["db"] = db
	r := f.must("up", []string{"api"}, request())
	if statuses(r) != "db=failed,api=held" {
		t.Fatalf("held: %+v", r)
	}
	if !strings.Contains(r.Items[1].Reason, "db") || strings.Join(r.Items[1].Next, " ") != strings.Join(f.c.guide("project", "logs", "db"), " ") {
		t.Fatalf("held item %+v", r.Items[1])
	}
	if got := f.owned("api"); len(got) != 0 {
		t.Fatalf("api was created while held: %v", got)
	}
}

func TestReplaceCopiesCurrentSourcesAndKeepsDependencies(t *testing.T) {
	f := newFixture(t)
	first := f.must("up", []string{"api"}, request())
	db, oldAPI := first.Items[0].ContainerID, first.Items[1].ContainerID
	// Changed while Watch was not running: a new file, an edit, a deletion.
	f.write("app/index.html", "two")
	f.write("app/new.txt", "new")
	f.write("settings.txt", "second")
	if err := os.Remove(filepath.Join(f.workspace, "app", "sub", "keep.txt")); err != nil {
		t.Fatal(err)
	}
	second := f.must("up", []string{"api"}, request())
	if statuses(second) != "api=replaced" {
		t.Fatalf("replace: %+v", second)
	}
	api := second.Items[0].ContainerID
	if got := f.owned("api"); len(got) != 1 || got[0] != api {
		t.Fatalf("api containers after replace %v, want %s (old %s)", got, api, oldAPI)
	}
	if files := strings.Join(strings.Fields(docker(t, "exec", api, "sh", "-c", "find /app -type f | sort")), " "); files != "/app/index.html /app/new.txt" {
		t.Fatalf("sources after replace: %q", files)
	}
	if body := docker(t, "exec", api, "cat", "/app/index.html"); body != "two" {
		t.Fatalf("index %q", body)
	}
	if body := docker(t, "exec", api, "cat", "/etc/app/settings.txt"); body != "second" {
		t.Fatalf("watched file %q", body)
	}
	if got := f.owned("db"); len(got) != 1 || got[0] != db {
		t.Fatalf("db was touched: %v (was %s)", got, db)
	}
	// Restarted outside Devtools, as Compose Watch sync+restart does.
	docker(t, "restart", "-t", "0", api)
	if s := f.service(f.status(), "api"); s.Restarts != 1 || s.State != "running" {
		t.Fatalf("external restart %+v", s)
	}
	// Removed outside Devtools, as `docker compose down` does.
	docker(t, "rm", "-f", api)
	s := f.service(f.status(), "api")
	if s.State != PhaseRemovedOutside || !strings.Contains(s.Reason, "removed outside Devtools") || strings.Join(s.Next, " ") != strings.Join(f.c.guide("project", "up", "api"), " ") {
		t.Fatalf("removed outside %+v", s)
	}
	if r := f.must("up", []string{"api"}, request()); statuses(r) != "api=started" {
		t.Fatalf("up after removal %+v", r)
	}
}

func TestUnrecordedContainerHoldsTheService(t *testing.T) {
	f := newFixture(t)
	// Compose started db itself: api waits on it with the same remedy.
	foreignDB := docker(t, "run", "-d", "--network", f.network, "--network-alias", "db",
		"--label", dockerspec.LabelProject+"="+f.project, "--label", dockerspec.LabelService+"=db", testImage, "sleep", "3600")
	held := f.must("up", []string{"api"}, request())
	if statuses(held) != "db=held,api=held" || strings.Join(held.Items[1].Next, " ") != "docker container rm -f -v "+foreignDB {
		t.Fatalf("dependent of held db: %+v", held)
	}
	docker(t, "container", "rm", "-f", "-v", foreignDB)
	f.must("up", []string{"db"}, request())
	// Compose recreated api as its own container (`--profile managed up`).
	foreign := docker(t, "run", "-d", "--network", f.network, "--network-alias", "api",
		"--label", dockerspec.LabelProject+"="+f.project, "--label", dockerspec.LabelService+"=api", testImage, "sleep", "3600")
	s := f.status()
	if len(s.Unrecorded) != 1 || s.Unrecorded[0].ID != foreign || s.Unrecorded[0].Service != "api" {
		t.Fatalf("unrecorded %+v", s.Unrecorded)
	}
	r := f.must("up", []string{"api"}, request())
	if statuses(r) != "api=held" || strings.Join(r.Items[0].Next, " ") != "docker container rm -f -v "+foreign {
		t.Fatalf("overlap: %+v", r)
	}
	if got := f.owned("api"); len(got) != 0 {
		t.Fatalf("api created despite overlap: %v", got)
	}
	docker(t, append([]string{}, r.Items[0].Next[1:]...)...)
	if r := f.must("up", []string{"api"}, request()); statuses(r) != "api=started" {
		t.Fatalf("after guidance: %+v", r)
	}
}

func TestVolumesAcrossLossAndStateReset(t *testing.T) {
	f := newFixture(t)
	first := f.must("up", []string{"db"}, request())
	docker(t, "exec", first.Items[0].ContainerID, "sh", "-c", "echo kept > /data/row")
	f.must("down", []string{"db"}, request())
	again := f.must("up", []string{"db"}, request())
	if row := docker(t, "exec", again.Items[0].ContainerID, "cat", "/data/row"); row != "kept" {
		t.Fatalf("named volume after down/up: %q", row)
	}
	volume := f.service(f.status(), "db").Volumes[0]
	f.must("down", []string{"db"}, request())
	docker(t, "volume", "rm", volume)
	held := f.must("up", []string{"db"}, request())
	if statuses(held) != "db=held" || strings.Join(held.Items[0].Next, " ") != strings.Join(f.c.guide("project", "up", "db", "--new-volume", "data"), " ") {
		t.Fatalf("lost volume: %+v", held)
	}
	accepted := f.must("up", []string{"db"}, request(), "data")
	if statuses(accepted) != "db=started" {
		t.Fatalf("new volume: %+v", accepted)
	}
	replacement := f.service(f.status(), "db").Volumes[0]
	if replacement == volume {
		t.Fatalf("volume name reused: %s", replacement)
	}
	// `docker compose down -v` removed the controller state; the running db
	// and its volume are no longer recorded.
	if err := os.RemoveAll(f.c.Store.Root); err != nil {
		t.Fatal(err)
	}
	reported, err := f.c.ReportOnce(context.Background())
	if err != nil || len(reported) != 1 || reported[0].ID != replacement || strings.Join(reported[0].Next, " ") != "docker volume rm "+replacement {
		t.Fatalf("report once: %+v %v", reported, err)
	}
	if again, err := f.c.ReportOnce(context.Background()); err != nil || len(again) != 0 {
		t.Fatalf("reported twice: %+v %v", again, err)
	}
	held = f.must("up", []string{"db"}, request())
	if statuses(held) != "db=held" || held.Items[0].Next[0] != "docker" || !strings.Contains(held.Items[0].Reason, "no record") {
		t.Fatalf("leftover db: %+v", held)
	}
	docker(t, held.Items[0].Next[1:]...)
	fresh := f.must("up", []string{"db"}, request())
	if statuses(fresh) != "db=started" {
		t.Fatalf("after removing leftover: %+v", fresh)
	}
	if v := f.service(f.status(), "db").Volumes[0]; v == replacement || v == volume {
		t.Fatalf("unrecorded volume reconnected: %s", v)
	}
	if out := docker(t, "volume", "ls", "-q", "--filter", "name="+replacement); out != replacement {
		t.Fatalf("unrecorded volume removed: %q", out)
	}
}

// use switches the fixture's controller to one profile's records.
// The store is picked per call, as the control service does.
func (f *fixture) use(base string, id Identity) {
	f.c = &Controller{Engine: f.c.Engine, Project: f.c.Project, EngineID: f.c.EngineID, Workspace: f.c.Workspace, Guide: f.c.Guide, StopTimeout: f.c.StopTimeout, ReadyTimeout: f.c.ReadyTimeout,
		Lock: &sync.Mutex{}, Resolve: func(write bool) (Store, error) {
			if write {
				return ProfileStore(base, id)
			}
			return PeekStore(base, id)
		}}
}

func TestRestoredProfileKeepsItsOwnRecords(t *testing.T) {
	f := newFixture(t)
	base := filepath.Join(t.TempDir(), "state")
	// The profile ran db before it stored any value; its first value gives it
	// an ID, and its records follow.
	f.use(base, Identity{Profile: "dev"})
	first := f.must("up", []string{"db"}, request())
	original := Identity{Profile: "dev", ProfileID: "aaaa", StorageGeneration: "g1"}
	readBefore := time.Now()
	f.use(base, original)
	// A status while a request holds the records reads them where they are,
	// without waiting.
	f.c.Lock.Lock()
	if s := f.status(); len(s.Services) != 1 || s.Services[0].ContainerID != first.Items[0].ContainerID || len(s.Unrecorded) != 0 {
		t.Fatalf("records before the first value, read during a request: %+v", s)
	}
	// Only a call holding the lock moves them.
	if _, err := os.Stat(filepath.Join(base, "profiles", Identity{Profile: "dev"}.Key())); err != nil {
		t.Fatalf("records moved while a request held them: %v", err)
	}
	f.c.Lock.Unlock()
	if s := f.status(); len(s.Services) != 1 || s.Services[0].ContainerID != first.Items[0].ContainerID || len(s.Unrecorded) != 0 {
		t.Fatalf("records before the first value: %+v", s)
	}
	// A request that read the profile before the value arrived, without the
	// ID, still finds the records that moved.
	f.use(base, Identity{Profile: "dev", ReadAt: readBefore})
	if s := f.status(); len(s.Services) != 1 || s.Services[0].ContainerID != first.Items[0].ContainerID || len(s.Unrecorded) != 0 {
		t.Fatalf("request without the ID after the move: %+v", s)
	}
	// One that reads no ID after the move, such as a backup without values
	// restored under the name, does not take them.
	f.use(base, Identity{Profile: "dev", ReadAt: time.Now()})
	if s := f.status(); len(s.Services) != 0 || len(s.Unrecorded) == 0 || s.Unrecorded[0].ID != first.Items[0].ContainerID || !strings.Contains(s.Unrecorded[0].Reason, "earlier copy of profile dev") {
		t.Fatalf("profile without values after the move: %+v", s)
	}
	f.use(base, original)
	docker(t, "exec", first.Items[0].ContainerID, "sh", "-c", "echo original > /data/row")
	volume := f.service(f.status(), "db").Volumes[0]

	// A backup restored as profile copy: the running db is not its own.
	f.use(base, Identity{Profile: "copy", Name: "restored", ProfileID: "bbbb", StorageGeneration: "g2"})
	s := f.status()
	if len(s.Services) != 0 || len(s.Unrecorded) != 2 {
		t.Fatalf("restored profile status: %+v", s)
	}
	for _, u := range s.Unrecorded {
		switch {
		case u.Kind == "container" && u.ID == first.Items[0].ContainerID && u.Profile == "dev" && strings.Join(u.Next, " ") == "docker container rm -f -v "+u.ID:
		case u.Kind == "volume" && u.ID == volume && u.Profile == "dev" && len(u.Next) == 0:
		default:
			t.Fatalf("unrecorded for the restored profile: %+v", u)
		}
	}
	volumes := docker(t, "volume", "ls", "-q", "--filter", "label="+dockerspec.OwnerProject+"="+f.project)
	held := f.must("up", []string{"db"}, request())
	if after := docker(t, "volume", "ls", "-q", "--filter", "label="+dockerspec.OwnerProject+"="+f.project); after != volumes {
		t.Fatalf("a held start changed volumes:\n%s\nwas\n%s", after, volumes)
	}
	if statuses(held) != "db=held" || !strings.Contains(held.Items[0].Reason, "profile dev") || strings.Join(held.Items[0].Next, " ") != "docker container rm -f -v "+first.Items[0].ContainerID {
		t.Fatalf("overlap with another profile: %+v", held)
	}
	// At startup only a volume no profile records is reported.
	leftover := "dvt-" + f.project + "-data-leftover"
	docker(t, "volume", "create", "--label", dockerspec.OwnerEngine+"=engine-test", "--label", dockerspec.OwnerProject+"="+f.project, leftover)
	boot := &Controller{Engine: f.c.Engine, Store: Store{Root: base, Base: base}, Project: f.c.Project, EngineID: f.c.EngineID}
	if reported, err := boot.ReportOnce(context.Background()); err != nil || len(reported) != 1 || reported[0].ID != leftover {
		t.Fatalf("startup report: %+v %v", reported, err)
	}
	docker(t, held.Items[0].Next[1:]...)
	fresh := f.must("up", []string{"db"}, request())
	if statuses(fresh) != "db=started" {
		t.Fatalf("after guidance: %+v", fresh)
	}
	if v := f.service(f.status(), "db").Volumes[0]; v == volume {
		t.Fatalf("restored profile took the original volume %s", v)
	}

	// Back on the original profile: its db was removed, its volume stays,
	// and the copy's running db is held as another profile's.
	f.use(base, original)
	if got := f.service(f.status(), "db"); got.State != PhaseRemovedOutside {
		t.Fatalf("original db after removal: %+v", got)
	}
	held = f.must("up", []string{"db"}, request())
	// Messages use the name the user sees, not the storage name.
	if statuses(held) != "db=held" || !strings.Contains(held.Items[0].Reason, "profile restored") {
		t.Fatalf("original profile beside the copy: %+v", held)
	}
	f.use(base, Identity{Profile: "copy", Name: "restored", ProfileID: "bbbb", StorageGeneration: "g2"})
	f.must("down", []string{"db"}, request())
	f.use(base, original)
	back := f.must("up", []string{"db"}, request())
	if statuses(back) != "db=started" {
		t.Fatalf("original profile after the copy stopped: %+v", back)
	}
	if row := docker(t, "exec", back.Items[0].ContainerID, "cat", "/data/row"); row != "original" {
		t.Fatalf("original profile lost its volume: %q", row)
	}
}

func TestReplaceLeavesOneContainerAfterFailuresAndLostAnswers(t *testing.T) {
	f := newFixture(t)
	f.must("up", []string{"db"}, request())
	healthy := f.specs["db"]
	broken := healthy
	broken.Ready = &dockerspec.Healthcheck{Test: []string{"CMD", "false"}, Interval: "1s", Timeout: "1s", Retries: 1}
	f.specs["db"] = broken
	if r := f.must("up", []string{"db"}, request()); statuses(r) != "db=failed" {
		t.Fatalf("unready replacement: %+v", r)
	}
	if got := f.owned("db"); len(got) != 1 {
		t.Fatalf("db containers after a failed replace: %v", got)
	}
	f.specs["db"] = healthy
	if r := f.must("up", []string{"db"}, request()); statuses(r) != "db=replaced" {
		t.Fatalf("replace after failure (no hold by its own container): %+v", r)
	}
	// The old container is removed but the answer is lost.
	id := request()
	f.engine.loseRemove.Store(1)
	if _, err := f.apply("up", []string{"db"}, id); err == nil {
		t.Fatal("lost remove answer was not reported")
	}
	r := f.must("up", []string{"db"}, id)
	if statuses(r) != "db=replaced" {
		t.Fatalf("resumed replace: %+v", r)
	}
	if got := f.owned("db"); len(got) != 1 || got[0] != r.Items[0].ContainerID {
		t.Fatalf("db containers after resumed replace %v, want %s", got, r.Items[0].ContainerID)
	}
	// A create interrupted after the engine made the container: the same
	// request adopts it, and nothing is left unrecorded.
	id = request()
	f.cancelNext = true
	if _, err := f.apply("up", []string{"db"}, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted create: %v", err)
	}
	r = f.must("up", []string{"db"}, id)
	if statuses(r) != "db=replaced" {
		t.Fatalf("after interrupted create: %+v", r)
	}
	if got := f.owned("db"); len(got) != 1 || got[0] != r.Items[0].ContainerID {
		t.Fatalf("db containers %v, want %s", got, r.Items[0].ContainerID)
	}
	if s := f.status(); len(s.Unrecorded) != 0 {
		t.Fatalf("unrecorded after interrupted create: %+v", s.Unrecorded)
	}
	// The old container's remove never reached the engine, and the user
	// moves on with a new request instead of retrying.
	f.engine.failRemove.Store(1)
	if _, err := f.apply("up", []string{"db"}, request()); err == nil {
		t.Fatal("failed remove was not reported")
	}
	// A request abandoned after create: its container was never started.
	abandoned := request()
	f.engine.failStart.Store(1)
	if _, err := f.apply("up", []string{"db"}, abandoned); err == nil {
		t.Fatal("failed start was not reported")
	}
	r = f.must("up", []string{"db"}, request())
	if statuses(r) != "db=replaced" {
		t.Fatalf("new request after abandoned ones: %+v", r)
	}
	if got := f.owned("db"); len(got) != 1 || got[0] != r.Items[0].ContainerID {
		t.Fatalf("db containers after abandoned requests %v, want %s", got, r.Items[0].ContainerID)
	}
	// The abandoned request, retried, says what happened to its container
	// and leaves the current one alone.
	if late := f.must("up", []string{"db"}, abandoned); statuses(late) != "db=failed" || !strings.Contains(late.Items[0].Reason, "a later request replaced or stopped db") {
		t.Fatalf("retry of the abandoned request: %+v", late)
	}
	if got := f.owned("db"); len(got) != 1 || got[0] != r.Items[0].ContainerID {
		t.Fatalf("db containers after the late retry %v, want %s", got, r.Items[0].ContainerID)
	}
}

// A request retried after another one replaced the service treats the newer
// container as the one to replace; a failure on the way keeps it running.
func TestResumedRequestKeepsTheCurrentService(t *testing.T) {
	f := newFixture(t)
	f.must("up", []string{"api"}, request())
	stale := request()
	f.engine.failCreate.Store(1)
	if _, err := f.apply("up", []string{"api"}, stale); err == nil {
		t.Fatal("failed create was not reported")
	}
	current := f.must("up", []string{"api"}, request()).Items[0].ContainerID
	app := filepath.Join(f.workspace, "app")
	if err := os.Rename(app, app+".moved"); err != nil {
		t.Fatal(err)
	}
	if r := f.must("up", []string{"api"}, stale); statuses(r) != "api=failed" {
		t.Fatalf("retry without sources: %+v", r)
	}
	if got := f.owned("api"); len(got) != 1 || got[0] != current {
		t.Fatalf("api containers %v, want the current %s", got, current)
	}
	if s := f.service(f.status(), "api"); s.State != "running" || s.ContainerID != current {
		t.Fatalf("current api after the failed retry: %+v", s)
	}
	// The same ID with another readiness wait is another request.
	_, err := f.c.Apply(t.Context(), Request{Op: "up", RequestID: stale, Commands: []string{"api"}, ReadyTimeout: 5 * time.Second}, f.prepare)
	var conflict *Failure
	if !errors.As(err, &conflict) || conflict.Code != "request_conflict" {
		t.Fatalf("reused ID with another --timeout: %v", err)
	}
}

// A retried request reads the project again for executions that have not
// reached the engine, and keeps the spec of one the engine already created.
func TestRetryReadsTheCurrentSpecBeforeEffects(t *testing.T) {
	f := newFixture(t)
	env := func(id string) string {
		return docker(t, "inspect", "--format", "{{range .Config.Env}}{{println .}}{{end}}", id)
	}
	early := request()
	f.engine.failVolume.Store(1)
	if _, err := f.apply("up", []string{"db"}, early); err == nil {
		t.Fatal("failed volume create was not reported")
	}
	db := f.specs["db"]
	db.Env = map[string]string{"MARK": "edited"}
	f.specs["db"] = db
	r := f.must("up", []string{"db"}, early)
	if statuses(r) != "db=started" || !strings.Contains(env(r.Items[0].ContainerID), "MARK=edited") {
		t.Fatalf("retry before effects ran the old spec: %+v %s", r, env(r.Items[0].ContainerID))
	}
	late := request()
	f.engine.failStart.Store(1)
	if _, err := f.apply("up", []string{"api"}, late); err == nil {
		t.Fatal("failed start was not reported")
	}
	api := f.specs["api"]
	api.Env = map[string]string{"GREETING": "edited"}
	f.specs["api"] = api
	r = f.must("up", []string{"api"}, late)
	if statuses(r) != "api=started" || !strings.Contains(env(r.Items[0].ContainerID), "GREETING=hi") {
		t.Fatalf("retry after create changed the created container's spec: %+v", r)
	}
	if e, _, err := f.c.Store.Execution(r.Items[0].ExecutionID); err != nil || e.Spec.Env["GREETING"] != "hi" {
		t.Fatalf("recorded spec of the created container: %v %v", e.Spec.Env, err)
	}
}

// A dependency added while an interrupted request waited starts first on its
// retry, as it would for a new request.
func TestRetryFollowsChangedDependencies(t *testing.T) {
	f := newFixture(t)
	cache := f.specs["db"]
	cache.Service, cache.Volumes, cache.Ready, cache.Cmd = "cache", nil, nil, []string{"sleep", "3600"}
	cache.Labels = dockerspec.ComposeLabels(f.project, "cache", "hash-cache")
	f.specs["cache"] = cache
	id := request()
	f.engine.failVolume.Store(1)
	if _, err := f.apply("up", []string{"api"}, id); err == nil {
		t.Fatal("failed volume create was not reported")
	}
	api := f.specs["api"]
	api.DependsOn = append(append([]dockerspec.Dependency{}, api.DependsOn...), dockerspec.Dependency{Service: "cache", Condition: "service_started"})
	f.specs["api"] = api
	if r := f.must("up", []string{"api"}, id); statuses(r) != "db=started,cache=started,api=started" {
		t.Fatalf("retry after a dependency was added: %+v", r)
	}
	// A project that cannot be read leaves the retry to the recorded plan.
	g := newFixture(t)
	id = request()
	g.engine.failVolume.Store(1)
	if _, err := g.apply("up", []string{"api"}, id); err == nil {
		t.Fatal("failed volume create was not reported")
	}
	g.prepareErr = &Failure{Code: "config_invalid", Message: "devtools.toml is not valid"}
	if r := g.must("up", []string{"api"}, id); statuses(r) != "db=started,api=started" {
		t.Fatalf("retry with an unreadable project: %+v", r)
	}
}

func TestLostVolumeCreateAndCompletedDependency(t *testing.T) {
	f := newFixture(t)
	for _, counter := range []*atomic.Int32{&f.engine.loseVolume, &f.engine.failVolume} {
		id := request()
		counter.Store(1)
		if _, err := f.apply("up", []string{"db"}, id); err == nil {
			t.Fatal("lost volume create was not reported")
		}
		if r := f.must("up", []string{"db"}, id); !strings.HasPrefix(statuses(r), "db=") || r.Items[0].Status == StatusHeld || r.Items[0].Status == StatusFailed {
			t.Fatalf("same request after lost volume create: %+v", r)
		}
		f.must("down", []string{"db"}, request())
		if err := os.RemoveAll(f.c.Store.Root); err != nil {
			t.Fatal(err)
		}
	}
	init := dockerspec.Spec{Project: f.project, Service: "init", Image: dockerspec.Image{Ref: testImage}, Cmd: []string{"true"}, Networks: []dockerspec.Network{{Name: f.network}}, Labels: dockerspec.ComposeLabels(f.project, "init", "h")}
	app := dockerspec.Spec{Project: f.project, Service: "app", Image: dockerspec.Image{Ref: testImage}, Cmd: []string{"sleep", "3600"}, Networks: []dockerspec.Network{{Name: f.network}}, Labels: dockerspec.ComposeLabels(f.project, "app", "h"),
		DependsOn: []dockerspec.Dependency{{Service: "init", Condition: "service_completed_successfully"}}}
	f.specs["init"], f.specs["app"] = init, app
	if r := f.must("up", []string{"app"}, request()); statuses(r) != "init=started,app=started" {
		t.Fatalf("completed dependency: %+v", r)
	}
}

func TestSourceReincludesBelowIgnoredDirectory(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"sub/keep.txt", "sub/drop.txt", "top.txt"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	copied := func(s dockerspec.Sync) []string {
		var archive bytes.Buffer
		if err := writeSource(&archive, root, "", s, 0, 0); err != nil {
			t.Fatal(err)
		}
		var names []string
		reader := tar.NewReader(&archive)
		for {
			h, err := reader.Next()
			if err != nil {
				break
			}
			names = append(names, h.Name)
		}
		sort.Strings(names)
		return names
	}
	// The .dockerignore of the build context applies too, relative to it.
	for _, tc := range []struct {
		watched, context string
		ignore           []string
		want             string
	}{
		{".", ".", []string{"sub"}, "top.txt"},
		{"app", ".", []string{"app/sub/*", "!app/sub/keep.txt"}, "sub/ sub/keep.txt top.txt"},
		{"app", "app", []string{"top.txt", "sub/drop.txt"}, "sub/ sub/keep.txt"},
		{"app", "other", []string{"**"}, "sub/ sub/drop.txt sub/keep.txt top.txt"},
	} {
		got := strings.Join(copied(dockerspec.Sync{Path: tc.watched, Build: &dockerspec.BuildIgnore{Path: tc.context, Ignore: tc.ignore}}), " ")
		if got != tc.want {
			t.Errorf(".dockerignore %v of %s for %s copied %q, want %q", tc.ignore, tc.context, tc.watched, got, tc.want)
		}
	}
	names := copied(dockerspec.Sync{Path: ".", Ignore: []string{"sub", "!sub/keep.txt"}})
	if strings.Join(names, " ") != "sub/keep.txt top.txt" {
		t.Fatalf("archive %v", names)
	}
}

func TestJobRecordsExitAndCleansUp(t *testing.T) {
	f := newFixture(t)
	id := request()
	r := f.must("run", []string{"migrate"}, id)
	if statuses(r) != "db=started,migrate=exited" {
		t.Fatalf("run: %+v", r)
	}
	job := r.Items[1]
	if job.ExitCode == nil || *job.ExitCode != 4 || job.Logs == nil || job.Logs.Stderr != "to-stderr\n" {
		t.Fatalf("job %+v logs %+v", job, job.Logs)
	}
	if got := f.owned("migrate"); len(got) != 0 {
		t.Fatalf("job container left: %v", got)
	}
	var stdout, stderr bytes.Buffer
	if err := f.c.Logs(context.Background(), "migrate", 0, nil, &stdout, &stderr); err != nil || stderr.String() != "to-stderr\n" {
		t.Fatalf("job logs %q %q %v", stdout.String(), stderr.String(), err)
	}
	if replay := f.must("run", []string{"migrate"}, id); !replay.Replayed || *replay.Items[1].ExitCode != 4 {
		t.Fatalf("job replay %+v", replay)
	}
	if v := f.service(f.status(), "db").Volumes; len(v) != 1 {
		t.Fatalf("db volume %v", v)
	}
	// The job's container is removed but the answer is lost.
	lost := request()
	f.engine.failRemove.Store(1)
	if _, err := f.apply("run", []string{"migrate"}, lost); err == nil {
		t.Fatal("lost job remove answer was not reported")
	}
	if r := f.must("run", []string{"migrate"}, lost); statuses(r) != "migrate=exited" || *r.Items[0].ExitCode != 4 {
		t.Fatalf("resumed job: %+v", r)
	}
	if got := f.owned("migrate"); len(got) != 0 {
		t.Fatalf("job container left after resumed remove: %v", got)
	}
	down := f.must("down", []string{"db", "api"}, request())
	if statuses(down) != "db=stopped,=not_running" {
		t.Fatalf("down: %+v", down)
	}
	if got := f.owned("db"); len(got) != 0 {
		t.Fatalf("db container left: %v", got)
	}
}
