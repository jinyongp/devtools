//go:build !windows

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/paths"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/remoterun"
	"github.com/jinyongp/devtools/internal/testfs"
	"github.com/jinyongp/devtools/internal/testssh"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/vault"
)

// The test binary plays devtools under its own names, here and on the host. It
// has another name there until it is checked.
func TestMain(m *testing.M) {
	name := filepath.Base(os.Args[0])
	if name == "devtools" || name == "dvt" || len(os.Args) > 1 && os.Args[1] == "__remote" {
		main()
		return
	}
	os.Exit(m.Run())
}

// place is a computer of a user with a project that has values.
type place struct {
	t                     *testing.T
	folder, root, program string
	env                   []string
}

const passphrase = "synthetic-passphrase"

// raceExit takes away the second that the race detector adds to the end of each
// process.
const raceExit = "GORACE=atexit_sleep_ms=0"

func newPlace(t *testing.T, configuration string, files map[string]string) *place {
	t.Helper()
	p := &place{t: t, folder: filepath.Join(testfs.TempDir(t), "shop"), root: testfs.TempDir(t)}
	programs := testfs.TempDir(t)
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p.program = filepath.Join(programs, "devtools")
	// macOS checks each new program once, which takes a while.
	if os.Link(source, p.program) != nil {
		if output, err := exec.Command("cp", source, p.program).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, output)
		}
	}
	if err := os.Symlink("devtools", filepath.Join(programs, "dvt")); err != nil {
		t.Fatal(err)
	}
	p.env = []string{
		"PATH=" + programs + ":" + os.Getenv("PATH"), "HOME=" + testfs.TempDir(t), "LANG=C", "SHELL=/bin/sh",
		"DEVTOOLS_ISOLATED_ROOT=" + p.root, "DEVTOOLS_FORMAT=text", "FROM_SHELL=shell", "SHARED=shell", raceExit,
		// An agent does not get the progress, which depends on the speed.
		"AI_AGENT=test",
	}
	files["devtools.toml"] = configuration
	for name, text := range files {
		path := filepath.Join(p.folder, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0755); err != nil {
			t.Fatal(err)
		}
	}
	p.devtools(passphrase+"\n", "vault", "init", "--backend", "passphrase", "--passphrase-stdin")
	t.Cleanup(func() {
		// Locking the vault leaves the process that held its key.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		session, err := vault.OpenSessionClient(filepath.Join(p.data(), "vault"))
		if err == nil {
			err = session.Retire(ctx)
		}
		if err != nil {
			t.Errorf("the process of the vault stays: %v", err)
		}
	})
	return p
}

func (p *place) try(input string, arguments ...string) (string, int) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, p.program, arguments...)
	command.Dir, command.Env, command.Stdin = p.folder, p.env, strings.NewReader(input)
	command.Cancel, command.WaitDelay = p.hangs, 5*time.Second
	output, err := command.CombinedOutput()
	if command.ProcessState == nil {
		p.t.Fatal(err)
	}
	return string(output), command.ProcessState.ExitCode()
}

// hangs shows what runs for a command that does not end, and where its programs
// wait.
func (p *place) hangs() error {
	output, _ := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=,stat=,args=").Output()
	for line := range strings.Lines(string(output)) {
		if strings.Contains(line, p.program) || strings.Contains(line, p.folder) {
			p.t.Logf("%.200s", strings.TrimSpace(line))
		}
	}
	return exec.Command("pkill", "-QUIT", "-f", p.program).Run()
}

func (p *place) devtools(input string, arguments ...string) {
	p.t.Helper()
	if output, code := p.try(input, arguments...); code != 0 {
		p.t.Fatalf("devtools %v: exit code %d\n%s", arguments, code, output)
	}
}

func (p *place) data() string {
	directories, err := paths.Isolated(p.root)
	if err != nil {
		p.t.Fatal(err)
	}
	return directories.Data
}

// command is a program of the project, as devtools will send it.
func (p *place) command(arguments ...string) remoterun.Command {
	return remoterun.Command{
		Arguments: arguments, Environment: p.env, Profile: "shop", IsolatedRoot: p.root,
		ProfileOf: func(name string) (string, *protocol.Error) { return name, nil },
		Answer: func(ctx context.Context, r remoterun.ValuesRequest) (*values.Snapshot, *protocol.Error) {
			return values.CaptureCurrent(ctx, p.data(), r.Profile, r.Env, r.Inject, time.Now(), r.Selection)
		},
	}
}

// host is where the commands go.
type host struct {
	server *testssh.Server
	client *remote.Client
}

func newHost(t *testing.T, p *place) *host {
	t.Helper()
	h := &host{server: testssh.Start(t, "SHELL=/bin/sh", "LANG=C", raceExit)}
	h.client = &remote.Client{
		Name: "builder", Address: h.server.Address, SSH: h.server.Command, Sockets: remote.SocketDirectory(h.server.Directory),
		Build: remote.Build{Version: version, Commit: commit, Executable: p.program, Cache: testfs.TempDir(t), Sender: "0123456789abcdef"},
	}
	t.Cleanup(func() { _ = os.RemoveAll(h.client.Sockets) })
	return h
}

func (h *host) run(p *place, c remoterun.Command) (string, int) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	project := remoterun.Project{Folder: p.folder, Private: filepath.Join(p.root, "private"), Kept: filepath.Join(p.root, "kept"), Host: "builder", Exclude: []string{}}
	run, err := project.Prepare(ctx, c)
	if err != nil {
		p.t.Fatal(err)
	}
	defer run.Close()
	connection, err := h.client.Connect(ctx)
	if err != nil {
		p.t.Fatal(err)
	}
	var output bytes.Buffer
	result, err := run.Execute(ctx, connection, nil, &output, &output)
	if err != nil {
		p.t.Fatalf("%v\n%s", err, output.String())
	}
	return output.String(), result.Code
}

// plain removes what has to differ between the two computers.
func plain(p *place, h *host, text string) string {
	words := strings.Fields(strings.ReplaceAll(text, p.folder, "FOLDER"))
	for i, word := range words {
		if strings.HasPrefix(word, filepath.Join(h.server.Home, remote.Home, "work")) {
			words[i] = "FOLDER"
		}
	}
	return strings.Join(words, " ")
}

// TestValuesOfInnerRuns runs commands that run devtools again, here and on a
// host, which has to make no difference.
func TestValuesOfInnerRuns(t *testing.T) {
	p, h := shop(t)
	for _, test := range []struct{ name, script string }{
		{"a command", "dvt run show"},
		{"a program", "dvt run -- sh show.sh"},
		{"an environment", "dvt run staging; dvt run --env staging -- sh show.sh"},
		{"nested", "dvt run twice; dvt run -- dvt run -- dvt run staging"},
		{"a script", "sh below/inner.sh"},
		{"another directory", "cd below && dvt run show"},
		{"no values", "dvt run plain -- x"},
		{"the other name", "devtools run show"},
		{"a missing secret", "dvt run needs; echo $?"},
		{"an unknown environment", "dvt run --env nowhere -- sh show.sh; echo $?"},
		{"many at once", "for i in 1 2 3 4 5 6 7 8; do dvt run show 2>/dev/null & done; wait"},
		{"an exit code", "dvt run -- sh -c 'exit 9'; echo $?"},
		{"piped input", "echo typed | dvt run -- cat"},
	} {
		t.Run(test.name, func(t *testing.T) { p.compare(t, h, test.script) })
	}
}

// TestValuesInPackageScripts lets npm start devtools, as the scripts of a
// package do.
func TestValuesInPackageScripts(t *testing.T) {
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("this computer has no npm")
	}
	p, h := shop(t)
	if err := os.WriteFile(filepath.Join(p.folder, "package.json"), []byte(`{"name": "shop", "scripts": {"build": "dvt run show && npm run --silent check", "check": "dvt run -- sh show.sh"}}`), 0644); err != nil {
		t.Fatal(err)
	}
	p.env = append(p.env, "npm_config_update_notifier=false")
	if err := os.WriteFile(filepath.Join(h.server.Home, ".profile"), []byte("PATH='"+filepath.Dir(npm)+"':$PATH\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if here := p.compare(t, h, "npm run --silent build"); strings.Count(here, "common=two lines") != 2 {
		t.Error(here)
	}
}

// TestValuesAfterABreak asks for values while the connection is gone. The
// request waits for the next one.
func TestValuesAfterABreak(t *testing.T) {
	p, h := shop(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	notices := []remoterun.Notice{}
	project := remoterun.Project{
		Folder: p.folder, Private: filepath.Join(p.root, "private"), Kept: filepath.Join(p.root, "kept"), Host: "builder", Exclude: []string{},
		Connect: func(ctx context.Context) (remoterun.Connection, error) {
			// The request is made by now.
			time.Sleep(time.Second)
			return h.client.Connect(ctx)
		},
		Notify: func(n remoterun.Notice) { notices = append(notices, n) },
	}
	run, err := project.Prepare(ctx, p.command("sh", "-c", "echo up; sleep 0.2; dvt run show; echo $?"))
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	connection, err := h.client.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	output := &breaker{server: h.server}
	result, err := run.Execute(ctx, connection, nil, output, output)
	if want := "up\ncommon=two\nlines env=base secret=[REDACTED] shared=vault shell=shell\n0\n"; err != nil || result.Code != 0 || output.String() != want {
		t.Fatalf("%+v %v\n%s", result, err, output.String())
	}
	if len(notices) != 2 {
		t.Fatal(notices)
	}
}

// breaker ends the connections of a server with the first output.
type breaker struct {
	bytes.Buffer
	server *testssh.Server
	once   sync.Once
}

func (b *breaker) Write(data []byte) (int, error) {
	b.once.Do(b.server.Break)
	return b.Buffer.Write(data)
}

// secret is what no file and no list of processes may show. It is not in the
// program itself.
var secret = "synthetic-" + rand.Text()

// shop is a project with values, and a host for it.
func shop(t *testing.T) (*place, *host) {
	t.Helper()
	show := `echo "common=$COMMON env=$LEVEL secret=$TOKEN shared=$SHARED shell=$FROM_SHELL"`
	p := newPlace(t, `profile = "shop"

[commands.show]
exec = ["sh", "show.sh"]
inject = true

[commands.staging]
exec = ["sh", "show.sh"]
inject = true
env = "staging"

[commands.plain]
exec = ["sh", "-c", "echo plain $1", "plain"]

[commands.twice]
exec = ["dvt", "run", "show"]

[commands.needs]
exec = ["sh", "-c", "echo not reached"]
[commands.needs.requirements]
secs = ["MISSING"]

`, map[string]string{
		"show.sh":             show,
		"below/inner.sh":      "dvt run show",
		"other/devtools.toml": "profile = \"other\"\n[commands.show]\nexec = [\"sh\", \"-c\", \"echo $TOKEN\"]\ninject = true\n",
	})
	p.devtools("", "env", "create", "staging")
	p.devtools("", "var", "set", "COMMON", "--value", "two\nlines")
	p.devtools("", "var", "set", "LEVEL", "--value", "base")
	p.devtools("", "var", "set", "LEVEL", "--env", "staging", "--value", "")
	p.devtools("", "var", "set", "SHARED", "--value", "vault")
	p.devtools(secret, "secret", "set", "TOKEN", "--stdin")
	h := newHost(t, p)
	return p, h
}

// compare runs a script here and there.
func (p *place) compare(t *testing.T, h *host, script string) string {
	t.Helper()
	arguments := []string{"sh", "-c", script}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, arguments[0], arguments[1:]...)
	command.Dir, command.Env = p.folder, p.env
	output, _ := command.CombinedOutput()
	there, _ := h.run(p, p.command(arguments...))
	here := plain(p, h, string(output))
	if got := plain(p, h, there); got != here {
		t.Errorf("here\n%s\nthere\n%s", here, got)
	}
	return here
}

func TestValuesThatAreNotGiven(t *testing.T) {
	p, h := shop(t)
	asked := atomic.Int64{}
	command := func(script string) remoterun.Command {
		c := p.command("sh", "-c", script)
		answer := c.Answer
		c.Answer = func(ctx context.Context, r remoterun.ValuesRequest) (*values.Snapshot, *protocol.Error) {
			asked.Add(1)
			return answer(ctx, r)
		}
		return c
	}
	if output, _ := h.run(p, command("dvt run plain -- x; dvt config check >/dev/null && echo checked")); output != "plain x\nchecked\n" || asked.Load() != 0 {
		t.Errorf("a run without values: asked %d times\n%s", asked.Load(), output)
	}
	if output, _ := h.run(p, command(`dvt --isolated-root "$HOME/own" run show`)); strings.Contains(output, "two") || asked.Load() != 0 {
		t.Errorf("a run with its own storage: asked %d times\n%s", asked.Load(), output)
	}
	if output, _ := h.run(p, command("dvt run --profile other -- sh show.sh; echo $?; cd other && dvt run show; echo $?")); strings.Count(output, "only gets values of its own project") != 2 || strings.Count(output, "\n3\n") != 2 || asked.Load() != 0 {
		t.Errorf("another project: asked %d times\n%s", asked.Load(), output)
	}
	p.devtools("", "vault", "lock")
	if here := p.compare(t, h, "dvt run show; echo $?"); !strings.Contains(here, "vault unlock") {
		t.Errorf("a locked vault\n%s", here)
	}
}

// TestSecretsStayInMemory looks for a secret while it is in use and afterwards.
func TestSecretsStayInMemory(t *testing.T) {
	p, h := shop(t)
	c := p.command("sh", "-c", `dvt run -- sh -c 'test -n "$TOKEN" && echo present; ps -A -ww -o args= > "$HOME/processes"'; echo "$OUTER" | wc -c`)
	c.Values = []remoterun.Value{{Name: "OUTER", Value: secret, Secret: true}}
	if output, _ := h.run(p, c); strings.Fields(output)[0] != "present" || strings.Fields(output)[1] != strconv.Itoa(len(secret)+1) {
		t.Fatal(output)
	}
	for _, directory := range []string{h.server.Home, p.folder, filepath.Join(p.root, "private")} {
		output, err := exec.Command("grep", "-rlF", secret, directory).CombinedOutput()
		if len(output) > 0 || err == nil {
			t.Errorf("the secret is in %s", output)
		}
	}
}
