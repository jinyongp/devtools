package dockerctl

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/dockerlaunch"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

func hardened() dockerspec.Runtime {
	yes, grace := true, 3
	return dockerspec.Runtime{
		Restart: "unless-stopped", Memory: 128 << 20, MemorySwap: 128 << 20, PidsLimit: 64, NanoCPUs: 5e8, ShmSize: 1 << 20,
		ReadOnly: true, Tmpfs: map[string]string{"/run": "", "/scratch": "size=1m,mode=1777"},
		CapDrop: []string{"ALL"}, CapAdd: []string{"NET_BIND_SERVICE"}, SecurityOpt: []string{"no-new-privileges:true"},
		ExtraHosts: []string{"other.test:10.1.2.3", "host.docker.internal:host-gateway"},
		Init:       &yes, StopSignal: "SIGINT", StopSeconds: &grace,
		Ulimits: []dockerspec.Ulimit{{Name: "nofile", Soft: 512, Hard: 1024}},
		Logging: &dockerspec.Logging{Driver: "json-file", Options: map[string]string{"max-size": "1m"}},
	}
}

// A service that gives up every capability and its writable root still gets
// its values and sources, and its command runs with exactly the
// capabilities its Compose service declares, as root or another user.
func TestHardenedServicesReceiveValues(t *testing.T) {
	f := newFixture(t)
	f.launcherFixture()
	for _, user := range []string{"nobody", "root"} {
		s := f.specs["app"]
		s.User, s.Runtime = user, hardened()
		s.Sync = []dockerspec.Sync{{Path: "app", Target: "/srv/app", Action: "sync"}}
		s.Cmd = []string{"sh", "-c", `grep -E 'CapPrm|CapEff|CapBnd|NoNewPrivs' /proc/self/status | tr -d '\t'; echo "env=$TOKEN file=$(cat /run/secrets/token)"
cat /srv/app/index.html; echo; touch /etc/x 2>/dev/null || echo root-is-read-only; touch /scratch/x /run/x && echo tmpfs-is-writable; grep -c other.test /etc/hosts; ulimit -n; trap 'exit 0' INT; echo end; sleep 3600 & wait`}
		// Its healthcheck runs as root and reads the user's own secret.
		s.Ready = &dockerspec.Healthcheck{Test: []string{"CMD", "cat", "/run/secrets/token"}, Interval: "1s", Timeout: "2s", Retries: 2}
		if user == "nobody" {
			s.Runtime.Tmpfs["/run"] = "mode=1777"
		}
		f.specs["app"] = s
		r, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": input("v1")})
		if err != nil || r.Items[0].Status != StatusStarted && r.Items[0].Status != StatusReplaced {
			t.Fatalf("%s: %v %+v", user, err, r)
		}
		id := r.Items[0].ContainerID
		eventually(t, "the command prints", func() bool { return strings.Contains(rawLogs(t, id), "end\n") })
		logs := rawLogs(t, id)
		// NET_BIND_SERVICE is bit 10; only root holds it, both may at most.
		held := "0000000000000400"
		if user == "nobody" {
			held = "0000000000000000"
		}
		for _, want := range []string{"CapPrm:" + held, "CapEff:" + held, "CapBnd:0000000000000400", "NoNewPrivs:1", "env=" + envSecret + " file=" + fileSecret, "one\n", "root-is-read-only", "tmpfs-is-writable\n1\n512\n"} {
			if !strings.Contains(logs, want) {
				t.Errorf("%s: %q missing in:\n%s", user, want, logs)
			}
		}
		got := docker(t, "inspect", id, "--format", "{{.HostConfig.RestartPolicy.Name}} {{.HostConfig.Memory}} {{.HostConfig.PidsLimit}} {{.HostConfig.NanoCpus}} {{.HostConfig.ShmSize}} {{.HostConfig.Init}} {{.Config.StopSignal}} {{.Config.StopTimeout}} {{.HostConfig.LogConfig.Config}}")
		if got != "unless-stopped 134217728 64 500000000 1048576 true SIGINT 3 map[max-size:1m]" {
			t.Errorf("%s: engine settings %s", user, got)
		}
		// Init runs as root and still passes the signal on to the command.
		docker(t, "stop", id)
		if code := docker(t, "inspect", id, "--format", "{{.State.ExitCode}}"); code != "0" {
			t.Errorf("%s: a stop did not reach the command, exit code %s:\n%s", user, code, rawLogs(t, id))
		}
	}

	// Values asked for with --env need room for the launcher too, and are
	// refused before the running container is touched.
	s := f.specs["app"]
	s.Values.Inject, s.Secrets, s.Runtime.PidsLimit = false, nil, 4
	f.specs["app"] = s
	in, before := input("v1"), f.owned("app")
	in.Files, in.Select.Inject = nil, true
	if _, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": in}); err == nil || !strings.Contains(err.Error(), "pids_limit 4 is too low") || strings.Join(f.owned("app"), " ") != strings.Join(before, " ") {
		t.Fatalf("too few processes: %v", err)
	}

	// A job runs once, with everything but the restart policy.
	task := f.specs["task"]
	task.Runtime = hardened()
	task.Cmd = []string{"sh", "-c", "exit 3"}
	f.specs["task"] = task
	job, err := f.deliver("run", []string{"task"}, map[string]dockerlaunch.Input{"task": input("v1")})
	if err != nil || job.Items[0].ExitCode == nil || *job.Items[0].ExitCode != 3 {
		t.Fatalf("job: %v %+v", err, job.Items)
	}
}

// lateLauncher leaves the launcher out of the first process listing, as one
// taken right after the engine reports a start can.
type lateLauncher struct {
	Engine
	hidden atomic.Bool
}

func (l *lateLauncher) Processes(ctx context.Context, id string) ([]string, error) {
	if !l.hidden.Swap(true) {
		return nil, nil
	}
	return l.Engine.Processes(ctx, id)
}

// A service that fails right after its start, before the start is recorded,
// gets its values at every start its restart policy makes, and counts as
// ready once one of them holds.
func TestRestartPolicyDeliversValuesAtEachStart(t *testing.T) {
	f := newFixture(t)
	f.launcherFixture()
	f.c.Engine = &lateLauncher{Engine: f.engine}
	// The engine restarts the service while its first delivery is still
	// being recorded.
	f.c.Now = func() time.Time {
		time.Sleep(700 * time.Millisecond)
		return time.Now()
	}
	watch, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = f.c.Redeliver(watch, func(line string) { t.Log(line) }) }()
	time.Sleep(300 * time.Millisecond)

	s := f.specs["app"]
	s.User = "root"
	s.Runtime.Restart = "always"
	s.Cmd = []string{"sh", "-c", `echo "start=$TOKEN"; echo x >> /tries; [ $(wc -l < /tries) -ge 4 ] || exit 7; touch /tmp/ready; exec sleep 3600`}
	s.Ready = &dockerspec.Healthcheck{Test: []string{"CMD", "test", "-f", "/tmp/ready"}, Interval: "1s", Timeout: "1s", Retries: 5}
	f.specs["app"] = s
	r, err := f.deliver("up", []string{"app"}, map[string]dockerlaunch.Input{"app": input("v1")})
	if err != nil || statuses(r) != "app=started" {
		t.Fatalf("up: %v %+v\n%s", err, r, rawLogs(t, r.Items[0].ContainerID))
	}
	id := r.Items[0].ContainerID
	if logs := rawLogs(t, id); strings.Count(logs, "start="+envSecret) != 4 {
		t.Fatalf("starts:\n%s", logs)
	}
	if got := f.service(f.status(), "app"); got.State != "running" || got.Restarts != 3 || got.Reason != "" {
		t.Fatalf("status: %+v", got)
	}
}

// The engine starts a stopped container with restart: always again when it
// restarts itself. Such a container is stopped like any other before its
// replacement uses the same volume, and before it is removed.
func TestAStoppedContainerThatCameBackIsStoppedAgain(t *testing.T) {
	f := newFixture(t)
	s := f.specs["db"]
	s.Service, s.Labels, s.Ready = "store", dockerspec.ComposeLabels(f.project, "store", "hash-store"), nil
	s.Runtime.Restart = "always"
	s.Volumes = []dockerspec.Volume{{Type: "volume", Name: "log", Target: "/log"}}
	good := []string{"sh", "-c", `echo start >> /log/x; trap 'echo stop >> /log/x; exit 0' TERM; sleep 3600 & wait`}
	up := func(cmd []string, want string) Result {
		t.Helper()
		s.Cmd = cmd
		f.specs["store"] = s
		r := f.must("up", []string{"store"}, request())
		if statuses(r) != want {
			t.Fatalf("up: %+v", r)
		}
		return r
	}
	old := up(good, "store=started").Items[0].ContainerID
	volume := f.service(f.status(), "store").Volumes[0]
	log := func() string {
		return strings.Join(strings.Fields(docker(t, "run", "--rm", "-v", volume+":/log:ro", testImage, "cat", "/log/x")), " ")
	}
	eventually(t, "it starts", func() bool { return log() == "start" })
	up([]string{"/no/such/program"}, "store=failed")
	docker(t, "start", old)
	eventually(t, "it starts again", func() bool { return log() == "start stop start" })
	if got := f.service(f.status(), "store"); got.State != "running" || got.ExitCode != nil {
		t.Fatalf("status: %+v", got)
	}
	up(good, "store=replaced")
	eventually(t, "the replacement starts after the old one stopped", func() bool { return log() == "start stop start stop start" })

	up([]string{"/no/such/program"}, "store=failed")
	docker(t, "start", f.service(f.status(), "store").ContainerID)
	eventually(t, "it starts again", func() bool { return strings.HasSuffix(log(), "stop start stop start") })
	f.must("down", []string{"store"}, request())
	if got := log(); !strings.HasSuffix(got, "stop start stop") {
		t.Fatalf("down did not let it stop: %s", got)
	}
}

// Status stays readable while the engine waits to restart a service, and
// says why it ended and where to look.
func TestStatusOfAServiceThatKeepsRestarting(t *testing.T) {
	f := newFixture(t)
	s := f.specs["db"]
	s.Service, s.Labels, s.Ready = "loop", dockerspec.ComposeLabels(f.project, "loop", "hash-loop"), nil
	s.Runtime = dockerspec.Runtime{Restart: "always", Memory: 8 << 20, MemorySwap: 8 << 20}
	s.Cmd = []string{"sh", "-c", "sleep 0.3; tail /dev/zero"}
	f.specs["loop"] = s
	if r, err := f.apply("up", []string{"loop"}, request()); err != nil || statuses(r) != "loop=started" {
		t.Fatalf("up: %v %+v", err, r)
	}
	eventually(t, "the engine waits to restart it", func() bool { return f.service(f.status(), "loop").State == "restarting" })
	eventually(t, "status shows a restart between two starts", func() bool {
		got := f.service(f.status(), "loop")
		return got.State == "restarting" && got.Restarts >= 2 && got.ExitCode != nil && *got.ExitCode == 137 &&
			strings.Contains(got.Reason, "memory limit") && strings.Join(got.Next, " ") == strings.Join(f.c.guide("project", "logs", "loop"), " ")
	})
	if r, err := f.apply("down", []string{"loop"}, request()); err != nil {
		t.Fatalf("down: %v %+v", err, r)
	}
	if left := f.owned("loop"); len(left) != 0 {
		t.Fatalf("left after down: %v", left)
	}

	// A policy that gives up reports how the service ended.
	s.Runtime = dockerspec.Runtime{Restart: "on-failure", RestartRetries: 1}
	s.Cmd = []string{"sh", "-c", "exit 9"}
	s.Ready = &dockerspec.Healthcheck{Test: []string{"CMD", "true"}, Interval: "5s", Timeout: "1s", Retries: 2}
	f.specs["loop"] = s
	if r, err := f.apply("up", []string{"loop"}, request()); err != nil || statuses(r) != "loop=failed" || !strings.Contains(r.Items[0].Reason, "exited with code 9") {
		t.Fatalf("up: %v %+v", err, r)
	}
}
