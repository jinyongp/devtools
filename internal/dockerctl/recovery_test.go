package dockerctl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerlaunch"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

func (f *fixture) add(service string, cmd ...string) dockerspec.Spec {
	s := dockerspec.Spec{Project: f.project, Service: service, Image: dockerspec.Image{Ref: testImage}, Cmd: cmd, Networks: []dockerspec.Network{{Name: f.network}}, Labels: dockerspec.ComposeLabels(f.project, service, "hash-"+service)}
	f.specs[service] = s
	return s
}

func (f *fixture) logs(command string, tail int) string {
	f.t.Helper()
	var out bytes.Buffer
	if err := f.c.Logs(context.Background(), command, tail, nil, &out, &out); err != nil {
		f.t.Fatal(err)
	}
	return out.String()
}

// eventually waits for something a container does by itself.
func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !check(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

// What a Compose file takes out of an image's own settings is taken out of
// the container: its entrypoint, health check and environment.
func TestComposeRemovesImageSettings(t *testing.T) {
	f := newFixture(t)
	docker(t, "pull", "--quiet", "--platform", "linux/"+runtime.GOARCH, pgImage)
	s := f.add("bare", "sleep", "3600")
	s.Image.Ref = pgImage
	s.Entrypoint = []string{}
	s.UnsetEnv = []string{"PGDATA"}
	s.Ready = &dockerspec.Healthcheck{Test: []string{"NONE"}}
	s.Volumes = []dockerspec.Volume{{Type: "volume", Target: "/scratch"}}
	f.specs["bare"] = s
	r := f.must("up", []string{"bare"}, request())
	if statuses(r) != "bare=started" {
		t.Fatalf("up: %+v", r)
	}
	var seen []struct {
		Config struct {
			Entrypoint  []string
			Healthcheck *struct{ Test []string }
		}
		Mounts []struct{ Destination string }
	}
	if err := json.Unmarshal([]byte(docker(t, "container", "inspect", r.Items[0].ContainerID)), &seen); err != nil {
		t.Fatal(err)
	}
	got := seen[0]
	if env := docker(t, "exec", r.Items[0].ContainerID, "env"); !strings.Contains(env, "PG_MAJOR=") || strings.Contains(env, "PGDATA") {
		t.Fatalf("environment:\n%s", env)
	}
	if len(got.Config.Entrypoint) != 0 || got.Config.Healthcheck == nil || got.Config.Healthcheck.Test[0] != "NONE" || !strings.Contains(fmt.Sprint(got.Mounts), "/scratch") {
		t.Fatalf("container settings: %+v", got)
	}
	// The unnamed volume is the container's own: it is no recorded volume.
	if v := f.service(f.status(), "bare").Volumes; len(v) != 0 {
		t.Fatalf("recorded volumes: %v", v)
	}
}

// A service joins only this project's networks, and says what to do when
// one is missing.
func TestNetworksOfOtherProjectsHoldTheStart(t *testing.T) {
	f := newFixture(t)
	other := f.project + "-other"
	docker(t, "network", "create", "--label", "com.docker.compose.project=someone", other)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", other).Run() })
	for name, want := range map[string]string{other: "belongs to Compose project someone", f.project + "-none": "does not exist"} {
		s := f.add("app", "sleep", "3600")
		s.Networks = []dockerspec.Network{{Name: name}}
		f.specs["app"] = s
		if r := f.must("up", []string{"app"}, request()); statuses(r) != "app=held" || !strings.Contains(r.Items[0].Reason, want) || len(f.owned("app")) != 0 {
			t.Fatalf("%s: %+v", name, r)
		}
	}
}

// An external network connects projects. One that is missing is named with
// the command that creates it, and a name another project already answers to
// there holds the start without touching that project.
func TestExternalNetworkJoinsProjects(t *testing.T) {
	f := newFixture(t)
	shared, neighbor := f.project+"-shared", f.project+"-web-1"
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", neighbor).Run()
		_ = exec.Command("docker", "network", "rm", shared).Run()
	})
	s := f.add("app", "sleep", "3600")
	s.Networks = append(s.Networks, dockerspec.Network{Name: shared, Aliases: []string{"shop-app"}, External: true})
	f.specs["app"] = s
	r := f.must("up", []string{"app"}, request())
	if statuses(r) != "app=held" || !strings.Contains(r.Items[0].Reason, "external network "+shared+" does not exist") {
		t.Fatalf("missing network: %+v", r)
	}
	docker(t, r.Items[0].Next[1:]...)
	docker(t, "run", "-d", "--name", neighbor, "--network", shared, "--network-alias", "app", "--label", dockerspec.LabelProject+"=web", "--label", dockerspec.LabelService+"=front", testImage, "sleep", "300")
	r = f.must("up", []string{"app"}, request())
	if statuses(r) != "app=held" || !strings.Contains(r.Items[0].Reason, "service front of Compose project web also answers to app on external network "+shared) || strings.Contains(strings.Join(r.Items[0].Next, " "), "rm") {
		t.Fatalf("shared name: %+v", r)
	}
	docker(t, "network", "disconnect", shared, neighbor)
	// A container answers to its own name as well.
	docker(t, "network", "connect", "--alias", "front", shared, neighbor)
	s.Networks[1].Aliases = []string{"shop-app", neighbor}
	r = f.must("up", []string{"app"}, request())
	if statuses(r) != "app=held" || !strings.Contains(r.Items[0].Reason, "also answers to "+neighbor) {
		t.Fatalf("container name: %+v", r)
	}
	// A name used only on the project's own network does not clash there.
	s.Networks[0].Aliases, s.Networks[1].Aliases = []string{"front"}, []string{"shop-app"}
	r = f.must("up", []string{"app"}, request())
	if statuses(r) != "app=started" {
		t.Fatalf("own names: %+v", r)
	}
	docker(t, "exec", neighbor, "ping", "-c1", "shop-app")
	docker(t, "exec", r.Items[0].ContainerID, "ping", "-c1", neighbor)
	if r = f.must("up", []string{"app"}, request()); r.Items[0].Status != StatusReplaced && r.Items[0].Status != StatusRunning {
		t.Fatalf("again: %+v", r)
	}
	f.must("down", []string{"app"}, request())
	docker(t, "network", "inspect", shared)
}

// A request that failed halfway leaves nothing out of reach: status names
// its container, and down without names or under a new name stops it.
func TestDownStopsEverythingRecorded(t *testing.T) {
	f := newFixture(t)
	f.engine.loseAfterStart.Store(true)
	if _, err := f.apply("up", []string{"db"}, request()); err == nil {
		t.Fatal("the lost answer was not reported")
	}
	if s := f.service(f.status(), "db"); s.State != "running" || s.Reason == "" || strings.Join(s.Next, " ") != strings.Join(f.c.guide("project", "up", "db"), " ") {
		t.Fatalf("interrupted start: %+v", s)
	}
	if r := f.must("down", nil, request()); statuses(r) != "db=stopped" || len(f.owned("db")) != 0 {
		t.Fatalf("down without names: %+v", r)
	}

	f.must("up", []string{"db"}, request())
	f.c.Targets = map[string]string{"database": "db"}
	if got := f.logs("database", 0); got != "" {
		t.Fatalf("logs under the new name: %q", got)
	}
	if r := f.must("down", []string{"database"}, request()); statuses(r) != "db=stopped" || len(f.owned("db")) != 0 {
		t.Fatalf("down under the new name: %+v", r)
	}
}

// Losing the answer to a create leaves neither a second container nor a
// block for a later request.
func TestALaterRequestSettlesLostCreates(t *testing.T) {
	f := newFixture(t)
	f.cancelNext = true
	if _, err := f.apply("up", []string{"db"}, request()); err == nil {
		t.Fatal("the lost create was not reported")
	}
	if left := f.status().Unrecorded; len(left) != 0 {
		t.Fatalf("reported as another's: %+v", left)
	}
	if r := f.must("up", []string{"db"}, request()); r.Items[0].Status == StatusHeld || r.Items[0].Status == StatusFailed || len(f.owned("db")) != 1 {
		t.Fatalf("later request: %+v %v", r, f.owned("db"))
	}
	f.must("down", nil, request())

	// The volume of a request that never got it is not lost data.
	s := f.add("store", "sleep", "3600")
	s.Volumes = []dockerspec.Volume{{Type: "volume", Name: "fresh", Target: "/data"}}
	f.specs["store"] = s
	f.engine.failVolume.Store(1)
	if _, err := f.apply("up", []string{"store"}, request()); err == nil {
		t.Fatal("the failed volume create was not reported")
	}
	if r := f.must("up", []string{"store"}, request()); statuses(r) != "store=started" {
		t.Fatalf("after a volume that was never made: %+v", r)
	}
}

// Whether a data volume was initialized by the container that runs on it
// does not depend on requests that failed before they started one.
func TestTheFirstContainerOnAVolume(t *testing.T) {
	f := newFixture(t)
	first := func(r Result) bool {
		t.Helper()
		e, found, err := f.c.Store.Execution(r.Items[0].ExecutionID)
		if err != nil || !found {
			t.Fatalf("execution: %v %v", found, err)
		}
		ok, err := f.c.firstOn(e, "data")
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	f.engine.failCreate.Store(1)
	if _, err := f.apply("up", []string{"db"}, request()); err == nil {
		t.Fatal("the failed create was not reported")
	}
	// migrate mounts the volume too, in the request that starts db.
	if r := f.must("run", []string{"migrate"}, request()); statuses(r) != "db=started,migrate=exited" || !first(r) {
		t.Fatalf("the first request that started one: %+v", r)
	}
	s := f.specs["db"]
	s.Env = map[string]string{"CHANGED": "1"}
	f.specs["db"] = s
	if r := f.must("up", []string{"db"}, request()); first(r) {
		t.Fatalf("a replacement counts as the first: %+v", r)
	}
}

func TestFailedReplacementSaysWhatStopped(t *testing.T) {
	f := newFixture(t)
	f.add("app", "sleep", "3600")
	f.must("up", []string{"app"}, request())
	f.add("app", "/no/such/program")
	r := f.must("up", []string{"app"}, request())
	if statuses(r) != "app=failed" || !r.Items[0].Changed || !strings.Contains(r.Items[0].Reason, "that ran before is stopped") {
		t.Fatalf("failed replacement: %+v", r)
	}
}

// A one-shot service whose start was answered too late runs once.
func TestAResumedOneShotRunsOnce(t *testing.T) {
	f := newFixture(t)
	s := f.add("init", "sh", "-c", "echo ran >> /data/runs")
	s.Volumes = []dockerspec.Volume{{Type: "volume", Name: "data", Target: "/data"}}
	f.specs["init"] = s
	s = f.add("app", "sh", "-c", "cat /data/runs; exec sleep 3600")
	s.Volumes = []dockerspec.Volume{{Type: "volume", Name: "data", Target: "/data"}}
	s.DependsOn = []dockerspec.Dependency{{Service: "init", Condition: "service_completed_successfully"}}
	f.specs["app"] = s
	id := request()
	f.engine.loseAfterStart.Store(true)
	if _, err := f.apply("up", []string{"app"}, id); err == nil {
		t.Fatal("the lost answer was not reported")
	}
	docker(t, "wait", f.owned("init")[0])
	if r := f.must("up", []string{"app"}, id); !strings.HasSuffix(statuses(r), "app=started") {
		t.Fatalf("resumed: %+v", r)
	}
	eventually(t, "the service prints the runs", func() bool { return f.logs("app", 0) != "" })
	if got := f.logs("app", 0); got != "ran\n" {
		t.Fatalf("runs: %q", got)
	}
}

// A job that runs long leaves other requests alone, is listed, and stops
// like a service; the request that waited for it reports that.
func TestARunningJobCanBeStopped(t *testing.T) {
	f := newFixture(t)
	f.add("slow", "sh", "-c", "echo begun; sleep 300; echo finished")
	f.add("app", "sleep", "3600")
	type outcome struct {
		r   Result
		err error
	}
	done := make(chan outcome, 1)
	id := request()
	go func() {
		r, err := f.apply("run", []string{"slow"}, id)
		done <- outcome{r, err}
	}()
	running := func(service string) bool {
		s, err := f.c.Status(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range s.Services {
			if item.Service == service && item.State == "running" {
				return item.Kind == "job"
			}
		}
		return false
	}
	eventually(t, "the job is listed as running", func() bool { return running("slow") })
	began := time.Now()
	if r := f.must("up", []string{"app"}, request()); statuses(r) != "app=started" || time.Since(began) > 30*time.Second {
		t.Fatalf("beside the job: %+v after %s", r, time.Since(began))
	}
	if r := f.must("down", []string{"slow"}, request()); statuses(r) != "slow=stopped" {
		t.Fatalf("down: %+v", r)
	}
	got := <-done
	if got.err != nil || statuses(got.r) != "slow=exited" || !strings.Contains(got.r.Items[0].Reason, "project down") || got.r.Items[0].Logs == nil || got.r.Items[0].Logs.Stdout != "begun\n" || len(f.owned("slow")) != 0 {
		t.Fatalf("stopped job: %v %+v", got.err, got.r)
	}
}

// A job that ended while nothing waited for it is recorded by the next
// request, whatever that is.
func TestTheNextRequestSettlesAnAbandonedJob(t *testing.T) {
	f := newFixture(t)
	f.add("task", "sh", "-c", "sleep 1; echo result")
	f.add("app", "sleep", "3600")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.c.Apply(ctx, Request{Op: "run", RequestID: request(), Commands: []string{"task"}}, f.prepare)
		done <- err
	}()
	eventually(t, "the job runs", func() bool {
		out, err := exec.Command("docker", "ps", "-q", "--filter", "label="+dockerspec.OwnerProject+"="+f.project).Output()
		return err == nil && len(out) > 0
	})
	cancel()
	if err := <-done; err == nil {
		t.Fatal("the interrupted request did not say so")
	}
	docker(t, "wait", f.owned("task")[0])
	f.must("up", []string{"app"}, request())
	if left := f.owned("task"); len(left) != 0 || f.logs("task", 0) != "result\n" {
		t.Fatalf("abandoned job: %v %q", left, f.logs("task", 0))
	}
}

// unreadable answers for containers whose log driver keeps nothing to read.
type unreadable struct{ Engine }

func (unreadable) Logs(context.Context, string, int, io.Writer, io.Writer) error {
	return &dockerengine.Error{Status: 501, Message: "configured logging driver does not support reading"}
}

// A job left behind is settled by the command status names for it, and one
// whose output the engine refuses to read ends with its exit code instead of
// failing every request after it.
func TestAnAbandonedJobNeverBlocks(t *testing.T) {
	f := newFixture(t)
	f.add("task", "sh", "-c", "sleep 1; exit 3")
	f.add("app", "sleep", "3600")
	abandon := func() {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := f.c.Apply(ctx, Request{Op: "run", RequestID: request(), Commands: []string{"task"}}, f.prepare)
			done <- err
		}()
		eventually(t, "the job runs", func() bool {
			out, err := exec.Command("docker", "ps", "-q", "--filter", "label="+dockerspec.OwnerProject+"="+f.project, "--filter", "label="+dockerspec.OwnerService+"=task").Output()
			return err == nil && len(out) > 0
		})
		cancel()
		<-done
		docker(t, "wait", f.owned("task")[0])
	}
	abandon()
	s := f.service(f.status(), "task")
	if strings.Join(s.Next, " ") != strings.Join(f.c.guide("project", "down", "task"), " ") {
		t.Fatalf("abandoned job: %+v", s)
	}
	if r := f.must("down", []string{"task"}, request()); statuses(r) != "task=stopped" || len(f.owned("task")) != 0 {
		t.Fatalf("the named command: %+v", r)
	}

	f.c.Engine = unreadable{f.engine}
	r := f.must("run", []string{"task"}, request())
	if statuses(r) != "task=exited" || *r.Items[0].ExitCode != 3 || !strings.Contains(r.Items[0].Reason, "does not support reading") {
		t.Fatalf("unreadable output: %+v", r)
	}
	abandon()
	if r := f.must("up", []string{"app"}, request()); statuses(r) != "app=started" || len(f.owned("task")) != 0 {
		t.Fatalf("beside an unreadable job: %+v", r)
	}
}

// The command suggested for a service devtools.toml no longer has works
// after its container was removed outside Devtools.
func TestDownClearsAServiceThatIsGone(t *testing.T) {
	f := newFixture(t)
	f.add("app", "sleep", "3600")
	f.must("up", []string{"app"}, request())
	f.c.Targets = map[string]string{}
	docker(t, "rm", "-f", f.owned("app")[0])
	if s := f.service(f.status(), "app"); strings.Join(s.Next, " ") != strings.Join(f.c.guide("project", "down", "app"), " ") {
		t.Fatalf("status: %+v", s)
	}
	if r := f.must("down", []string{"app"}, request()); statuses(r) != "app=stopped" || !strings.Contains(r.Items[0].Reason, "removed outside") {
		t.Fatalf("down: %+v", r)
	}
	if r := f.must("down", []string{"app"}, request()); r.Items[0].Status != StatusAbsent {
		t.Fatalf("down again: %+v", r)
	}
}

// A command that runs as another user than root owns its sources and can
// open its output again, an explicit --env injects values it does not
// declare, and a secret of several lines stays masked where a log is cut.
func TestValuesForACommandOfAnotherUser(t *testing.T) {
	f := newFixture(t)
	f.launcherFixture()
	const key = "s3cret-1\ns3cret-2\ns3cret-3"
	s := f.specs["app"]
	s.Values.Inject = false
	s.Sync = []dockerspec.Sync{{Path: "app", Target: "/srv/app", Action: "sync"}}
	s.Cmd = []string{"sh", "-c", `echo "owner=$(stat -c %u /srv/app/index.html)"; echo "again=$TOKEN" > /dev/stdout; echo "$KEY"; echo end; exec sleep 3600`}
	f.specs["app"] = s

	in := input("v1")
	in.Files = nil
	if _, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": in}); err == nil || !strings.Contains(err.Error(), "now needs secret file /run/secrets/token") || len(f.owned("app")) != 0 {
		t.Fatalf("a secret added meanwhile: %v", err)
	}

	in = input("v2")
	in.Env = append(in.Env, "KEY="+key)
	in.Patterns = append(in.Patterns, []byte(key))
	in.Select.Inject = true
	r, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": in})
	if err != nil || statuses(r) != "app=started" {
		t.Fatalf("up: %v %+v", err, r)
	}
	id := r.Items[0].ContainerID
	eventually(t, "the command prints", func() bool { return strings.Contains(rawLogs(t, id), "end\n") })
	if raw := rawLogs(t, id); !strings.Contains(raw, "owner=65534\n") || !strings.Contains(raw, "again="+envSecret+"\n") {
		t.Fatalf("output:\n%s", raw)
	}
	for tail := 0; tail <= 5; tail++ {
		if got := f.logs("app", tail); strings.Contains(got, "s3cret") || !strings.HasSuffix(got, "end\n") {
			t.Fatalf("last %d lines: %q", tail, got)
		}
	}
}

// slowCopy pauses halfway through each archive copied to one directory.
type slowCopy struct {
	Engine
	into string
}

func (s *slowCopy) CopyTo(ctx context.Context, id, path string, archive io.Reader, owned bool) error {
	if path == s.into {
		data, err := io.ReadAll(archive)
		if err != nil {
			return err
		}
		half := len(data) / 2
		archive = io.MultiReader(bytes.NewReader(data[:half]), pause(2*time.Second), bytes.NewReader(data[half:]))
	}
	return s.Engine.CopyTo(ctx, id, path, archive, owned)
}

type pause time.Duration

func (p pause) Read([]byte) (int, error) {
	time.Sleep(time.Duration(p))
	return 0, io.EOF
}

// Projects on one engine share the launcher volume: starting at once, each
// finds it whole, and a fill that a stopped control service left behind does
// not block the next one.
func TestProjectsFillTheLauncherVolumeAtOnce(t *testing.T) {
	fixtures := []*fixture{newFixture(t), newFixture(t)}
	for _, f := range fixtures {
		f.launcherFixture()
		f.c.Engine = &slowCopy{Engine: f.engine, into: LauncherMount}
	}
	volume := fixtures[0].launcherVolume
	_ = exec.Command("docker", "volume", "rm", volume).Run()
	// The second starts to write while the first is halfway, and is halfway
	// when the first reads back what it wrote.
	var wait sync.WaitGroup
	for i, f := range fixtures {
		wait.Go(func() {
			time.Sleep(time.Duration(i) * time.Second)
			if r, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": input("v1")}); err != nil || statuses(r) != "app=started" {
				t.Errorf("project %d: %v %+v", i, err, r)
			}
		})
	}
	wait.Wait()

	f := fixtures[0]
	before := abandonedFill
	abandonedFill = time.Second
	t.Cleanup(func() { abandonedFill = before })
	left := docker(t, "create", "--name", volume+"-fill", "--label", LabelLauncher+"=left", testImage)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", left).Run() })
	f.forgetInputs()
	if r, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": input("v2")}); err != nil || statuses(r) != "app=replaced" {
		t.Fatalf("after an abandoned fill: %v %+v", err, r)
	}
}

var _ Engine = (*dockerengine.Client)(nil)
