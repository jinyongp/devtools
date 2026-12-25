package dockerctl

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/dockerlaunch"
	"github.com/jinyongp/devtools/internal/dockerspec"
)

// pgImage moves PGDATA under /var/lib/postgresql in its own environment.
const pgImage = "postgres:18-alpine@sha256:4239b4eefbca93fc6c8acc998198c6fdccfdf74d1c05f4aebf882998bdc01411"

// A PostgreSQL data volume keeps the password it was initialized with: a
// changed secret is pointed out, and the one command it names sets it in the
// database while the data stays.
func TestAChangedDatabasePasswordIsSetInTheDatabase(t *testing.T) {
	f := newFixture(t)
	f.launcherFixture()
	docker(t, "pull", "--quiet", "--platform", "linux/"+runtime.GOARCH, pgImage)
	pg := dockerspec.Spec{Project: f.project, Service: "pg", Image: dockerspec.Image{Ref: pgImage}, Networks: []dockerspec.Network{{Name: f.network}}, Labels: dockerspec.ComposeLabels(f.project, "pg", "hash-pg")}
	pg.Env = map[string]string{"POSTGRES_PASSWORD_FILE": "/run/secrets/db_password"}
	pg.Values.Inject = true
	pg.Secrets = []dockerspec.Secret{{Name: "db_password", Vault: "DB_PASSWORD", Target: "/run/secrets/db_password", Mode: 0o400}}
	pg.Volumes = []dockerspec.Volume{{Type: "volume", Name: "pgdata", Target: "/var/lib/postgresql"}}
	pg.Ready = &dockerspec.Healthcheck{Test: []string{"CMD-SHELL", "pg_isready -U postgres -h 127.0.0.1"}, Interval: "1s", Timeout: "2s", Retries: 40}
	f.specs["pg"] = pg
	f.c.ReadyTimeout = time.Minute
	password := func(value, source string, env ...string) map[string]dockerlaunch.Input {
		return map[string]dockerlaunch.Input{"pg": {
			Version:  source + strings.Join(env, ","),
			Env:      env,
			Files:    []dockerlaunch.File{{Target: "/run/secrets/db_password", UID: dockerlaunch.Inherit, GID: dockerlaunch.Inherit, Mode: 0o400, Content: []byte(value)}},
			Patterns: [][]byte{[]byte(value)},
			Sources:  map[string]string{"db_password": source},
		}}
	}
	// login connects over the network, where PostgreSQL asks for the password.
	loginAs := func(id, user, value string) bool {
		return exec.Command("docker", "exec", "-e", "PGPASSWORD="+value, "-e", "PGUSER="+user, id, "sh", "-c", `psql -h "$(hostname -i)" -d postgres -tAc 'select 1'`).Run() == nil
	}
	login := func(id, value string) bool { return loginAs(id, "postgres", value) }
	up := func(inputs map[string]dockerlaunch.Input, volumes ...string) Result {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		r, err := f.c.Apply(ctx, Request{Op: "up", RequestID: request(), Commands: []string{"pg"}, Inputs: inputs, NewVolumes: volumes}, f.prepare)
		if err != nil {
			t.Fatalf("up: %v", err)
		}
		return r
	}

	first := up(password("first-pw", "value-1@1"))
	if statuses(first) != "pg=started" || first.Items[0].Reason != "" {
		t.Fatalf("first start: %+v", first.Items)
	}
	id := first.Items[0].ContainerID
	if !login(id, "first-pw") {
		t.Fatal("the database was not initialized with the delivered password")
	}
	docker(t, "exec", id, "psql", "-U", "postgres", "-c", "create table kept (v text); insert into kept values ('row')")

	// The stored password changes and the container is replaced: the file
	// holds the new one, the database the first.
	second := up(password("second-pw", "value-1@2"))
	id = second.Items[0].ContainerID
	wantNext := strings.Join(f.c.guide("project", "password", "pg"), " ")
	if statuses(second) != "pg=replaced" || !strings.Contains(second.Items[0].Reason, "keeps the password it was initialized with") || strings.Join(second.Items[0].Next, " ") != wantNext {
		t.Fatalf("changed password: %+v", second.Items)
	}
	if login(id, "second-pw") || !login(id, "first-pw") {
		t.Fatal("the database did not keep its first password")
	}
	if s := f.service(f.status(), "pg"); !strings.Contains(s.Reason, "keeps the password") || strings.Join(s.Next, " ") != wantNext {
		t.Fatalf("status of the changed password: %+v", s)
	}

	// The values moved on again before the guided command ran: the
	// container must receive them first.
	ctx := context.Background()
	if _, err := f.c.Password(ctx, "pg", password("third-pw", "value-1@3")); err == nil || !strings.Contains(err.Error(), "replace pg") {
		t.Fatalf("password not yet delivered: %v", err)
	} else {
		var failure *Failure
		if !errors.As(err, &failure) || strings.Join(failure.Next, " ") != strings.Join(f.c.guide("project", "up", "pg"), " ") {
			t.Fatalf("guidance for an undelivered password: %+v", err)
		}
	}

	// The guided command, with the values as they are now.
	item, err := f.c.Password(ctx, "pg", password("second-pw", "value-1@2"))
	if err != nil || !item.Changed {
		t.Fatalf("set password: %v %+v", err, item)
	}
	if !login(id, "second-pw") || login(id, "first-pw") {
		t.Fatal("the database does not use the stored password")
	}
	if row := docker(t, "exec", id, "psql", "-U", "postgres", "-tAc", "select v from kept"); row != "row" {
		t.Fatalf("data after the password change: %q", row)
	}
	if s := f.service(f.status(), "pg"); s.Reason != "" {
		t.Fatalf("status after the password change: %+v", s)
	}
	if again, err := f.c.Password(ctx, "pg", password("second-pw", "value-1@2")); err != nil || again.Changed {
		t.Fatalf("password set twice: %v %+v", err, again)
	}
	// Starting it again with the same value says nothing more.
	if third := up(password("second-pw", "value-1@2")); third.Items[0].Reason != "" || !login(third.Items[0].ContainerID, "second-pw") {
		t.Fatalf("start with the applied password: %+v", third.Items)
	}

	// A volume Devtools did not see created may keep any password, as one
	// made before it followed them: it says so, and the same command
	// settles it.
	state, err := f.c.Store.Project(f.project, f.c.EngineID)
	if err != nil {
		t.Fatal(err)
	}
	delete(state.DBAuth, "pg")
	if err := f.c.Store.SaveProject(state); err != nil {
		t.Fatal(err)
	}
	unknown := up(password("second-pw", "value-1@2"))
	if !strings.Contains(unknown.Items[0].Reason, "existed before Devtools followed") || strings.Join(unknown.Items[0].Next, " ") != wantNext {
		t.Fatalf("volume with an unknown password: %+v", unknown.Items)
	}
	if item, err := f.c.Password(ctx, "pg", password("second-pw", "value-1@2")); err != nil || !item.Changed {
		t.Fatalf("set an unknown password: %v %+v", err, item)
	}

	// In a project folder the data is followed the same way. The folder was
	// empty, so its password is known; emptied again, it starts over.
	f.c.Checkout = f.workspace
	if err := os.Mkdir(filepath.Join(f.workspace, "pg"), 0o777); err != nil {
		t.Fatal(err)
	}
	bound := pg
	bound.Service, bound.Labels = "bound", dockerspec.ComposeLabels(f.project, "bound", "hash-bound")
	bound.Volumes = []dockerspec.Volume{{Type: "bind", Path: "pg", Target: "/var/lib/postgresql"}}
	f.specs["bound"] = bound
	upBound := func(value, source string) Item {
		t.Helper()
		in := password(value, source)["pg"]
		r, err := f.deliver("up", []string{"bound"}, map[string]dockerlaunch.Input{"bound": in})
		if err != nil {
			t.Fatal(err)
		}
		return r.Items[0]
	}
	if item := upBound("one-pw", "value-1@1"); item.Status != StatusStarted || item.Reason != "" || !login(item.ContainerID, "one-pw") {
		t.Fatalf("empty folder: %+v", item)
	}
	if item := upBound("two-pw", "value-1@2"); !strings.Contains(item.Reason, "PostgreSQL in folder ./pg keeps the password") || !login(item.ContainerID, "one-pw") {
		t.Fatalf("changed password in a folder: %+v", item)
	}
	f.must("down", []string{"bound"}, request())
	docker(t, "run", "--rm", "-v", f.workspace+":/w", testImage, "find", "/w/pg", "-mindepth", "1", "-delete")
	if item := upBound("two-pw", "value-1@2"); item.Reason != "" || !login(item.ContainerID, "two-pw") {
		t.Fatalf("emptied folder: %+v", item)
	}
	// Once the record is dropped because another profile used the folder, a
	// later request does not rebuild it from what the old container found.
	later, err := f.c.Store.Project(f.project, f.c.EngineID)
	if err != nil {
		t.Fatal(err)
	}
	delete(later.DBAuth, "bound")
	inputs := map[string]dockerlaunch.Input{"bound": password("two-pw", "value-1@2")["pg"]}
	if err := f.c.followDBAuth(ctx, &later, Request{Op: "up", RequestID: request(), Inputs: inputs}, nil); err != nil || later.DBAuth["bound"].Volume != "./pg" || later.DBAuth["bound"].Initialized != "" {
		t.Fatalf("rebuilt record: %v %+v", err, later.DBAuth["bound"])
	}
	f.must("down", []string{"bound"}, request())
	docker(t, "run", "--rm", "-v", f.workspace+":/w", testImage, "find", "/w/pg", "-mindepth", "1", "-delete")

	// The volume is lost while the password moves on: the hold keeps the
	// guidance that resolves it, and the new volume starts from the file.
	// Both go outside Devtools, which still records pg.
	current := f.service(f.status(), "pg")
	docker(t, "rm", "-f", current.ContainerID)
	docker(t, "volume", "rm", current.Volumes[0])
	// The role comes from a value Devtools injects.
	fresh := password("fresh-pw", "value-2@1", "POSTGRES_USER=app")
	held := up(fresh)
	if statuses(held) != "pg=held" || strings.Join(held.Items[0].Next, " ") != strings.Join(f.c.guide("project", "up", "pg", "--new-volume", "pgdata"), " ") {
		t.Fatalf("lost volume with a changed password: %+v", held.Items)
	}
	started := up(fresh, "pgdata")
	if statuses(started) != "pg=started" || started.Items[0].Reason != "" || !loginAs(started.Items[0].ContainerID, "app", "fresh-pw") {
		t.Fatalf("new volume: %+v", started.Items)
	}
	moved := up(password("fresh-pw-2", "value-2@2", "POSTGRES_USER=app"))
	if !strings.Contains(moved.Items[0].Reason, "keeps the password") {
		t.Fatalf("changed password of the injected role: %+v", moved.Items)
	}
	if item, err := f.c.Password(ctx, "pg", password("fresh-pw-2", "value-2@2", "POSTGRES_USER=app")); err != nil || !item.Changed || !loginAs(moved.Items[0].ContainerID, "app", "fresh-pw-2") {
		t.Fatalf("set the injected role's password: %v %+v", err, item)
	}

	// Without the values the container received, its role is not guessed.
	f.forgetInputs(f.launcherVolume)
	if _, err := f.c.Password(ctx, "pg", nil); err == nil || !strings.Contains(err.Error(), "unlock the vault") {
		t.Fatalf("values not at hand: %v", err)
	}
	if _, err := f.c.Password(ctx, "pg", password("other-pw", "value-3@1", "POSTGRES_USER=app")); err == nil || !strings.Contains(err.Error(), "changed after it started") {
		t.Fatalf("values changed since the start: %v", err)
	}

	// A role stored as a secret is neither named on a command line nor kept
	// in the records.
	secretRole := password("fresh-pw-3", "value-2@3", "POSTGRES_USER=app")
	in := secretRole["pg"]
	in.Patterns = append(in.Patterns, []byte("app"))
	secretRole["pg"] = in
	up(secretRole)
	var failure *Failure
	if _, err := f.c.Password(ctx, "pg", secretRole); !errors.As(err, &failure) || failure.Code != "role_is_secret" || strings.Join(failure.Next, " ") != strings.Join(f.c.guide("var", "set", "POSTGRES_USER", "--stdin"), " ") {
		t.Fatalf("role stored as a secret: %v", err)
	}
	if state, err := f.c.Store.Project(f.project, f.c.EngineID); err != nil || state.DBAuth["pg"].Auth.Role != "" || state.DBAuth["pg"].Auth.Port != "" {
		t.Fatalf("record of the role: %v %+v", err, state.DBAuth["pg"])
	}
}
