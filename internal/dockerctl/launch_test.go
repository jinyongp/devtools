package dockerctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/dockerengine"
	"github.com/jinyongp/devtools/internal/dockerlaunch"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

var (
	launcherOnce sync.Once
	launcherPath string
	launcherErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if launcherPath != "" {
		_ = os.RemoveAll(filepath.Dir(launcherPath))
	}
	os.Exit(code)
}

// testLauncher builds the Devtools binary the way the image ships it.
func testLauncher(t *testing.T) string {
	t.Helper()
	launcherOnce.Do(func() {
		dir, err := os.MkdirTemp("", "dvt-launcher-test-")
		if err != nil {
			launcherErr = err
			return
		}
		launcherPath = filepath.Join(dir, "devtools")
		build := exec.Command("go", "build", "-trimpath", "-o", launcherPath, "../../cmd/devtools")
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
		if out, err := build.CombinedOutput(); err != nil {
			launcherErr = errors.New(string(out))
		}
	})
	if launcherErr != nil {
		t.Fatal(launcherErr)
	}
	return launcherPath
}

const (
	envSecret  = "env-s3cret-value"
	fileSecret = "file-s3cret-value"
)

func (f *fixture) launcherFixture() {
	f.c.Launcher = testLauncher(f.t)
	f.c.Inputs = &Inputs{}
	_, digest, err := f.c.launcherBinary()
	if err != nil {
		f.t.Fatal(err)
	}
	f.launcherVolume = "dvt-launcher-" + digest[:12]
	// Cleanups run last first: the containers go before their volume.
	f.t.Cleanup(func() {
		f.cleanup()
		_ = exec.Command("docker", "volume", "rm", f.launcherVolume).Run()
	})
	app := dockerspec.Spec{Project: f.project, Service: "app", Image: dockerspec.Image{Ref: testImage}, User: "nobody", Networks: []dockerspec.Network{{Name: f.network}}, Labels: dockerspec.ComposeLabels(f.project, "app", "hash-app")}
	app.Cmd = []string{"sh", "-c", `echo "env=$TOKEN home=$HOME"; ls -ln /run/secrets; cat /run/secrets/token; echo; id; exec sleep 3600`}
	app.Values.Inject = true
	app.Secrets = []dockerspec.Secret{{Name: "token", Vault: "TOKEN_FILE", Target: "/run/secrets/token", Mode: 0o400}}
	f.specs["app"] = app
	task := app
	task.Service, task.Labels = "task", dockerspec.ComposeLabels(f.project, "task", "hash-task")
	task.Cmd = []string{"sh", "-c", `echo "printed $TOKEN"; cat /run/secrets/token >&2`}
	f.specs["task"] = task
}

// forgetInputs empties what the control service holds, as a restart of it
// does, keeping the launchers it verified.
func (f *fixture) forgetInputs(verified ...string) {
	f.c.Inputs.mu.Lock()
	defer f.c.Inputs.mu.Unlock()
	f.c.Inputs.delivered = nil
	f.c.Inputs.verified = map[string]bool{}
	for _, name := range verified {
		f.c.Inputs.verified[name] = true
	}
}

func input(version string) dockerlaunch.Input {
	return dockerlaunch.Input{
		Version:  version,
		Env:      []string{"TOKEN=" + envSecret},
		Files:    []dockerlaunch.File{{Target: "/run/secrets/token", UID: dockerlaunch.Inherit, GID: dockerlaunch.Inherit, Mode: 0o400, Content: []byte(fileSecret)}},
		Patterns: [][]byte{[]byte(envSecret), []byte(fileSecret)},
	}
}

func (f *fixture) deliver(op string, commands []string, inputs map[string]dockerlaunch.Input) (Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return f.c.Apply(ctx, Request{Op: op, RequestID: request(), Commands: commands, Inputs: inputs}, f.prepare)
}

func rawLogs(t *testing.T, id string) string {
	t.Helper()
	var out bytes.Buffer
	if err := dockerengine.New("/var/run/docker.sock").Logs(context.Background(), id, 0, &out, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestValuesReachTheServiceOnlyThroughTheLauncher(t *testing.T) {
	f := newFixture(t)
	f.launcherFixture()

	// Without its input nothing is recorded or created.
	if _, err := f.deliver("up", []string{"app"}, nil); err == nil || !strings.Contains(err.Error(), "receives profile values") || len(f.owned("app")) != 0 {
		t.Fatalf("up without input: %v %v", err, f.owned("app"))
	}

	// Launchers of older builds: one no container uses, one still mounted.
	unused, mounted := "dvt-launcher-"+f.project[7:]+"aaaa", "dvt-launcher-"+f.project[7:]+"bbbb"
	for _, v := range []string{unused, mounted} {
		docker(t, "volume", "create", "--label", LabelLauncher+"=old", v)
	}
	holder := strings.TrimSpace(docker(t, "create", "--label", dockerspec.OwnerProject+"="+f.project, "-v", mounted+":/l", testImage))
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", holder).Run()
		_ = exec.Command("docker", "volume", "rm", unused, mounted).Run()
	})

	r, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": input("v1")})
	if err != nil || statuses(r) != "app=started" {
		t.Fatalf("up: %v %+v", err, r)
	}
	if left := docker(t, "volume", "ls", "-q", "--filter", "label="+LabelLauncher+"=old"); left != mounted {
		t.Fatalf("old launchers after the fill: %q", left)
	}
	id := r.Items[0].ContainerID
	var logs string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if logs = rawLogs(t, id); strings.Contains(logs, "uid=") {
			break
		}
	}
	// The command runs as the declared user with its own HOME, and sees the
	// value and a file owned by that user with the declared mode.
	for _, want := range []string{"env=" + envSecret + " home=/home", "-r--------    1 65534    65534", fileSecret, "uid=65534(nobody) gid=65534(nobody)"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("container output lacks %q:\n%s", want, logs)
		}
	}
	// The creation settings never hold a value.
	inspect := docker(t, "container", "inspect", id)
	if strings.Contains(inspect, "s3cret") {
		t.Fatalf("docker inspect shows a value:\n%s", inspect)
	}
	var settings []struct {
		Config struct{ User string }
	}
	if err := json.Unmarshal([]byte(inspect), &settings); err != nil || settings[0].Config.User != "0:0" {
		t.Fatalf("launcher user: %v %+v", err, settings)
	}
	// Logs shown by Devtools are masked; the record keeps only the version.
	var shown bytes.Buffer
	// The launcher's own confirmation is not part of what the service said.
	if err := f.c.Logs(context.Background(), "app", 0, nil, &shown, &shown); err != nil || strings.Contains(shown.String(), "s3cret") || !strings.Contains(shown.String(), "uid=65534") || strings.Contains(shown.String(), dockerlaunch.Ready) || !strings.Contains(rawLogs(t, id), dockerlaunch.Ready) {
		t.Fatalf("shown logs: %v\n%s", err, shown.String())
	}
	e, _, _ := f.c.Store.Execution(r.Items[0].ExecutionID)
	if e.Input == nil || e.Input.Version != "v1" || e.Input.DeliveredAt == nil || !e.Input.Secret {
		t.Fatalf("input record: %+v", e.Input)
	}
	// No file the control service keeps holds a value.
	var files int
	_ = filepath.Walk(filepath.Dir(f.c.Store.Root), func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			files++
			if data, _ := os.ReadFile(p); bytes.Contains(data, []byte("s3cret")) {
				t.Errorf("%s holds a value", p)
			}
		}
		return nil
	})
	if files == 0 {
		t.Fatal("no records were written")
	}

	// A restart outside Devtools gets the same values again.
	watch, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = f.c.Redeliver(watch, func(line string) { t.Log(line) }) }()
	time.Sleep(500 * time.Millisecond)
	docker(t, "restart", "--time", "1", id)
	starts := func() int { return strings.Count(rawLogs(t, id), "uid=65534") }
	for deadline := time.Now().Add(15 * time.Second); starts() < 2 && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
	}
	if logs := rawLogs(t, id); starts() != 2 || strings.Count(logs, "env="+envSecret) != 2 || strings.Count(logs, fileSecret) != 2 {
		t.Fatalf("after a restart:\n%s", logs)
	}
	if s := f.service(f.status(), "app"); s.Reason != "" || s.Restarts != 1 {
		t.Fatalf("status after the redelivered restart: %+v", s)
	}

	// After the control service restarts it has no values to deliver or mask
	// with: a restart waits and says so; a read of the same version masks
	// again, any other is refused.
	f.forgetInputs()
	docker(t, "restart", "--time", "1", id)
	if s := f.service(f.status(), "app"); s.State != "running" || !strings.Contains(s.Reason, "waits for its values") || strings.Join(s.Next, " ") != strings.Join(f.c.guide("project", "up", "app"), " ") {
		t.Fatalf("status of a restart without values: %+v", s)
	}
	if starts() != 2 {
		t.Fatal("the command started without its values")
	}
	if err := f.c.Logs(context.Background(), "app", 0, nil, &shown, &shown); err == nil || !strings.Contains(err.Error(), "unlock the vault") {
		t.Fatalf("logs without values: %v", err)
	}
	if err := f.c.Logs(context.Background(), "app", 0, map[string]dockerlaunch.Input{"app": input("v2")}, &shown, &shown); err == nil || !strings.Contains(err.Error(), "changed after it started") {
		t.Fatalf("logs with other values: %v", err)
	}
	shown.Reset()
	if err := f.c.Logs(context.Background(), "app", 0, map[string]dockerlaunch.Input{"app": input("v1")}, &shown, &shown); err != nil || strings.Contains(shown.String(), "s3cret") {
		t.Fatalf("logs with the same values: %v\n%s", err, shown.String())
	}

	// A launcher volume changed after Devtools filled it holds the start;
	// the next start fills it again.
	docker(t, "run", "--rm", "-v", f.launcherVolume+":/l", testImage, "sh", "-c", "rm /l/devtools && echo changed > /l/devtools")
	f.forgetInputs(f.launcherVolume)
	changed, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": input("v1")})
	if err != nil || statuses(changed) != "app=failed" || !strings.Contains(changed.Items[0].Reason, "is not this Devtools build") || strings.Join(changed.Items[0].Next, " ") != strings.Join(f.c.guide("project", "up", "app"), " ") {
		t.Fatalf("changed launcher: %v %+v", err, changed.Items)
	}
	again, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": input("v1")})
	if err != nil || statuses(again) != "app=replaced" {
		t.Fatalf("after the changed launcher: %v %+v", err, again.Items)
	}
	id = again.Items[0].ContainerID

	// A job's recorded output is masked too.
	job, err := f.deliver("run", []string{"task"}, map[string]dockerlaunch.Input{"task": input("v1")})
	if err != nil || statuses(job) != "task=exited" || job.Items[0].Logs == nil || !strings.Contains(job.Items[0].Logs.Stdout, "printed ") || strings.Contains(job.Items[0].Logs.Stdout+job.Items[0].Logs.Stderr, "s3cret") || strings.Contains(job.Items[0].Logs.Stdout, dockerlaunch.Ready) {
		t.Fatalf("job: %v %+v", err, job.Items)
	}
	// Its recorded output needs no values to be shown again.
	f.forgetInputs(f.launcherVolume)
	var recorded bytes.Buffer
	if err := f.c.Logs(context.Background(), "task", 0, nil, &recorded, &recorded); err != nil || !strings.Contains(recorded.String(), "printed ") || strings.Contains(recorded.String(), "s3cret") {
		t.Fatalf("recorded job output: %v\n%s", err, recorded.String())
	}

	// Values Devtools could not mask in the output stop the request before
	// anything is created.
	big := input("v3")
	big.Patterns = append(big.Patterns, bytes.Repeat([]byte("x"), 70<<10))
	before := f.owned("app")
	if _, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": big}); err == nil || !strings.Contains(err.Error(), "exceed what Devtools masks") || strings.Join(f.owned("app"), ",") != strings.Join(before, ",") {
		t.Fatalf("values too large to mask: %v", err)
	}

	// A user the image does not know stops the launcher before the command,
	// and the container goes.
	bad := f.specs["app"]
	bad.User = "ghost"
	f.specs["app"] = bad
	held, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": input("v1")})
	if err != nil || statuses(held) != "app=failed" || !strings.Contains(held.Items[0].Reason, "user ghost") {
		t.Fatalf("unknown user: %v %+v", err, held.Items)
	}
	if left := f.owned("app"); len(left) != 1 || left[0] != id {
		t.Fatalf("containers after the failed start: %v", left)
	}
}

// A request cut off while a launcher started is settled by what the launcher
// did: a command that ran with its values is kept, one that never got them is
// replaced.
func TestAnInterruptedDeliveryIsSettledByTheLauncher(t *testing.T) {
	f := newFixture(t)
	f.launcherFixture()
	f.c.Now = func() time.Time {
		if f.engine.dying.Swap(false) {
			panic(errDied)
		}
		return time.Now()
	}
	inputs := map[string]dockerlaunch.Input{"task": input("v1")}
	apply := func(id string) (r Result, err error, died bool) {
		defer func() {
			if v := recover(); v == errDied {
				died = true
			} else if v != nil {
				panic(v)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		r, err = f.c.Apply(ctx, Request{Op: "run", RequestID: id, Commands: []string{"task"}, Inputs: inputs}, f.prepare)
		return r, err, false
	}

	// Another Devtools build removed the launcher volume, and a container
	// mounting it made the engine create it empty: no container uses it,
	// so it is filled again without the user.
	docker(t, "volume", "create", f.launcherVolume)

	// The controller dies right after the launcher confirmed the values: the
	// job ran, and the resumed request collects it instead of running it again.
	id := request()
	f.engine.dieAfterStart.Store(true)
	if _, err, died := apply(id); !died {
		t.Fatalf("the controller did not die after the delivery: %v", err)
	}
	ran := f.owned("task")
	if len(ran) != 1 {
		t.Fatalf("task containers after the interruption: %v", ran)
	}
	docker(t, "wait", ran[0])
	// The control service came back as another Devtools build: the job ran
	// with the launcher it had, which is no reason to run it again.
	built := f.c.Launcher
	data, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "devtools")
	if err := os.WriteFile(other, append(data, 0), 0o755); err != nil {
		t.Fatal(err)
	}
	f.c.Launcher = other
	r, err, _ := apply(id)
	f.c.Launcher = built
	if err != nil || statuses(r) != "task=exited" || r.Items[0].ContainerID != ran[0] || r.Items[0].Logs == nil || !strings.Contains(r.Items[0].Logs.Stdout, "printed ") || strings.Contains(r.Items[0].Logs.Stdout+r.Items[0].Logs.Stderr, "s3cret") {
		t.Fatalf("resumed after the delivery: %v %+v", err, r.Items)
	}

	// The answer to the start is lost before the values were sent: the
	// launcher stops without them, and the resumed request replaces nothing
	// it ran but reports the job for a new run.
	id = request()
	f.engine.loseAfterStart.Store(true)
	if _, err, _ := apply(id); err == nil {
		t.Fatal("the lost answer was not reported")
	}
	ran = f.owned("task")
	if len(ran) != 1 {
		t.Fatalf("task containers after the lost answer: %v", ran)
	}
	docker(t, "wait", ran[0])
	r, err, _ = apply(id)
	if err != nil || len(r.Items) != 1 || r.Items[0].Status != StatusFailed || !strings.Contains(r.Items[0].Reason, "were not delivered before an interruption") || len(f.owned("task")) != 0 {
		t.Fatalf("resumed before the delivery: %v %+v", err, r.Items)
	}

	// The same happens while this control service still trusts the volume
	// it filled before: it is replaced and filled again.
	docker(t, "volume", "rm", f.launcherVolume)
	docker(t, "volume", "create", f.launcherVolume)
	f.forgetInputs(f.launcherVolume)
	if r, err, _ := apply(request()); err != nil || statuses(r) != "task=exited" || !strings.Contains(r.Items[0].Logs.Stdout, "printed ") {
		t.Fatalf("run after the volume was made again empty: %v %+v", err, r.Items)
	}

	// A container outside Devtools holds such a volume: the request waits,
	// and the guidance finds that container.
	docker(t, "volume", "rm", f.launcherVolume)
	docker(t, "volume", "create", f.launcherVolume)
	holder := docker(t, "create", "--name", f.project+"-holder", "-v", f.launcherVolume+":/held", testImage, "true")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", holder).Run() })
	r, err, _ = apply(request())
	if err != nil || len(r.Items) != 1 || r.Items[0].Status != StatusHeld || len(r.Items[0].Next) == 0 || r.Items[0].Next[0] != "docker" {
		t.Fatalf("volume held by another container: %v %+v", err, r.Items)
	}
	if listed := docker(t, append(r.Items[0].Next[1:], "-q", "--no-trunc")...); listed != holder {
		t.Fatalf("guidance %v listed %q, want %s", r.Items[0].Next, listed, holder)
	}
	docker(t, "rm", holder)
	if r, err, _ := apply(request()); err != nil || statuses(r) != "task=exited" {
		t.Fatalf("run after the holder was removed: %v %+v", err, r.Items)
	}
}

func TestSecretTargetsStayInTheSecretDirectory(t *testing.T) {
	spec := dockerspec.Spec{Engine: "e", Project: "p", Service: "s", Kind: dockerspec.KindService, Image: dockerspec.Image{Ref: "x"}, Labels: map[string]string{}}
	for target, ok := range map[string]bool{"/run/secrets/token": true, "/etc/app/token": false, "/run/secrets/a/b": false, "/run/secrets/.hidden": false} {
		s := spec
		s.Secrets = []dockerspec.Secret{{Name: "t", Vault: "T", Target: target, Mode: 0o400}}
		rejected := false
		for _, r := range s.Validate(nil) {
			if strings.HasPrefix(r.Field, "secrets[") {
				rejected = true
			}
		}
		if rejected == ok {
			t.Errorf("%s: rejected=%v", target, rejected)
		}
	}
	s := spec
	s.Secrets = []dockerspec.Secret{{Name: "t", Vault: "T", Target: "/run/secrets/t", Mode: 0o400}}
	s.Volumes = []dockerspec.Volume{{Type: "tmpfs", Target: "/run/secrets"}, {Type: "tmpfs", Target: "/devtools-launcher/x"}}
	if got := s.Validate(nil); len(got) < 2 {
		t.Fatalf("mounts over the reserved directories: %v", got)
	}
}
