//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/testfs"
	"github.com/jinyongp/devtools/internal/testssh"
)

// computers is a project here and a host that runs its commands.
type computers struct {
	*place
	server *testssh.Server
	// ssh is the program that devtools finds. It can fail as the real one does.
	ssh string
}

const remoteSettings = `profile = "shop"
[remote]
run_on = ["builder", "local"]
[remote.hosts.builder]
host_env = "BUILDER_HOST"
[remote.hosts.spare]
host_env = "SPARE_HOST"
[ports.web]
[tools.nosuchtool]
version = ">=1"

[commands.where]
exec = ["sh", "-c", "cat \"$HOME/where\"; echo problem >&2; exit 7"]
[commands.here]
exec = ["sh", "-c", "cat \"$HOME/where\""]
run_on = ["local"]
[commands.only]
exec = ["sh", "-c", "cat \"$HOME/where\""]
run_on = ["spare", "builder"]
[commands.web]
exec = ["sh", "-c", "cat \"$HOME/where\""]
serve = ["web"]
[commands.build]
exec = ["sh", "-c", "mkdir -p dist && cat certs/key > dist/out && echo made > made && git -c user.name=b -c user.email=b@x commit -qam 'chore: there' && git tag built"]
inputs = ["certs/key"]
outputs = ["dist/"]
[commands.secret]
exec = ["sh", "-c", "echo $TOKEN; dvt run inner"]
inject = true
[commands.inner]
exec = ["sh", "-c", "echo inner $TOKEN $(cat \"$HOME/where\")"]
inject = true
[commands.tool]
exec = ["true"]
tools = ["nosuchtool"]
`

func newComputers(t *testing.T) *computers {
	t.Helper()
	p := newPlace(t, remoteSettings, map[string]string{"text": "1\n", ".gitignore": "dist/\ncerts/\n"})
	c := &computers{place: p, server: testssh.Start(t, "SHELL=/bin/sh", "LANG=C", raceExit), ssh: filepath.Join(filepath.Dir(p.program), "ssh")}
	t.Cleanup(func() { _ = os.RemoveAll(remote.SocketDirectory(filepath.Join(p.data(), "remote"))) })
	home := testfs.TempDir(t)
	p.env = append(p.env, "HOME="+home, "GIT_CONFIG_GLOBAL="+os.DevNull)
	if err := errors.Join(os.WriteFile(filepath.Join(home, "where"), []byte("here\n"), 0600), os.WriteFile(filepath.Join(c.server.Home, "where"), []byte("there\n"), 0600)); err != nil {
		t.Fatal(err)
	}
	c.git("init", "-qb", "main")
	c.git("add", "-A")
	c.git("commit", "-qm", "chore: start")
	c.reach("")
	return c
}

func (c *computers) git(arguments ...string) string {
	c.t.Helper()
	command := exec.Command("git", append([]string{"-C", c.folder, "-c", "user.name=a", "-c", "user.email=a@x"}, arguments...)...)
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull)
	output, err := command.CombinedOutput()
	if err != nil {
		c.t.Fatalf("git %v: %v\n%s", arguments, err, output)
	}
	return strings.TrimSpace(string(output))
}

// reach lets ssh work, or end with an error of its own. Each use is noted.
func (c *computers) reach(problem string) {
	c.t.Helper()
	program, err := exec.LookPath("ssh")
	if err != nil {
		c.t.Fatal(err)
	}
	words := []string{"exec", program}
	for _, word := range c.server.Command[1:] {
		words = append(words, "'"+word+"'")
	}
	line := strings.Join(words, " ") + ` "$@"`
	if problem != "" {
		line = fmt.Sprintf("echo 'ssh: %s' >&2; exit 255", problem)
	}
	text := fmt.Sprintf("#!/bin/sh\necho used >> '%s.log'\n%s\n", c.ssh, line)
	if err := errors.Join(os.WriteFile(c.ssh+".new", []byte(text), 0755), os.Rename(c.ssh+".new", c.ssh)); err != nil {
		c.t.Fatal(err)
	}
}

// used tells how often ssh was started since the last call.
func (c *computers) used() int {
	text, _ := os.ReadFile(c.ssh + ".log")
	_ = os.Remove(c.ssh + ".log")
	return strings.Count(string(text), "used")
}

// until waits for something that another process does.
func (c *computers) until(problem string, done func() bool) {
	c.t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			c.t.Fatal(problem)
		}
	}
}

// command prepares devtools for a person or for another program.
func (c *computers) command(person bool, arguments ...string) *exec.Cmd {
	command := exec.Command(c.program, arguments...)
	command.Dir, command.Env = c.folder, append(slices.Clone(c.env), "BUILDER_HOST="+c.server.Address)
	if person {
		command.Env = append(command.Env, "AI_AGENT=", "DEVTOOLS_FORMAT=text")
	} else {
		command.Env = append(command.Env, "DEVTOOLS_FORMAT=json")
	}
	for _, name := range []string{"CLAUDECODE", "CODEX_SANDBOX"} {
		command.Env = append(command.Env, name+"=")
	}
	return command
}

// complete asks for candidates until there are some. On a busy computer none
// can arrive within the time that a shell waits for them.
func (c *computers) complete(words ...string) (output string) {
	c.t.Helper()
	c.until("no candidates", func() bool {
		command := c.command(false, "__complete")
		command.Stdin = strings.NewReader(strings.Join(words, "\x00") + "\x00")
		found, err := command.Output()
		if err != nil {
			c.t.Fatal(err)
		}
		output = string(found)
		return output != ""
	})
	return output
}

type answer struct {
	t             *testing.T
	code          int
	output, other string
}

func (c *computers) run(person bool, arguments ...string) answer {
	c.t.Helper()
	command := c.command(person, arguments...)
	var output, other bytes.Buffer
	command.Stdout, command.Stderr = &output, &other
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = c.hangs() })
	defer stop()
	began := time.Now()
	if err := command.Run(); command.ProcessState == nil {
		c.t.Fatal(err)
	}
	c.t.Logf("%v after %v", arguments, time.Since(began).Round(time.Millisecond))
	// The progress depends on the speed of the computer.
	shown := slices.DeleteFunc(strings.SplitAfter(other.String(), "\n"), func(line string) bool {
		first, rest, _ := strings.Cut(line, " ")
		return strings.HasSuffix(first, "ing") && (first != "Running" || strings.HasPrefix(rest, "devtools "))
	})
	return answer{c.t, command.ProcessState.ExitCode(), output.String(), strings.Join(shown, "")}
}

func (a answer) expect(code int, output, other string) {
	a.t.Helper()
	if a.code != code || a.output != output || a.other != other {
		a.t.Fatalf("exit code %d, output %q, other output %q\nwant %d, %q, %q", a.code, a.output, a.other, code, output, other)
	}
}

// failed checks the error for a program and returns its details.
func (a answer) failed(code int, reason string) map[string]any {
	a.t.Helper()
	var answer struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	text := a.other[max(0, strings.LastIndex(a.other, `{"schema_version"`)):]
	if err := json.Unmarshal([]byte(text), &answer); err != nil || a.code != code || answer.Error.Code+"/"+fmt.Sprint(answer.Error.Details["reason"]) != reason {
		a.t.Fatalf("exit code %d, %s/%v, %v\n%s%s\nwant %d, %s", a.code, answer.Error.Code, answer.Error.Details["reason"], err, a.output, a.other, code, reason)
	}
	return answer.Error.Details
}

// follow runs the command that an error suggests.
func (c *computers) follow(details map[string]any) answer {
	c.t.Helper()
	remedies, _ := details["remedies"].([]any)
	if len(remedies) != 1 {
		c.t.Fatalf("remedies: %v", remedies)
	}
	words := []string{}
	for _, word := range remedies[0].(map[string]any)["argv"].([]any) {
		words = append(words, word.(string))
	}
	return c.run(false, words[1:]...)
}

func (c *computers) write(name, text string) {
	c.t.Helper()
	path := filepath.Join(c.folder, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0755), os.WriteFile(path, []byte(text), 0644)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *computers) read(name string) string {
	text, err := os.ReadFile(filepath.Join(c.folder, name))
	if err != nil {
		return err.Error()
	}
	return string(text)
}

// TestPlacesOfARun chooses where commands run.
func TestPlacesOfARun(t *testing.T) {
	c := newComputers(t)
	c.run(true, "run", "where").expect(7, "there\n", "Running where on builder. Sent 3 files.\nproblem\n")
	// A program reads only what the command writes.
	c.run(false, "run", "where").expect(7, "there\n", "problem\n")
	c.run(true, "run", "only").expect(0, "there\n", "Running only on builder.\n")
	c.run(true, "run", "--on", "builder", "here").expect(0, "there\n", "Running here on builder.\n")
	c.run(true, "run", "--on", "builder", "--", "sh", "-c", "cat $HOME/where").expect(0, "there\n", "Running sh on builder.\n")
	c.used()
	for _, arguments := range [][]string{{"run", "here"}, {"run", "web"}, {"run", "--on", "local", "only"}} {
		c.run(true, arguments...).expect(0, "here\n", "")
	}
	c.run(false, "run", "--on", "nowhere", "here").failed(2, "invalid_argument/invalid_value")
	c.run(false, "run", "--on", "spare", "here").failed(3, "remote_host_missing/host_variable")
	c.run(false, "run", "--on", "builder", "web").failed(3, "remote_command_unsupported/needs_this_computer")
	c.run(false, "run", "--no-proxy", "where").failed(2, "invalid_argument/invalid_value")
	c.env = append(c.env, "DEVTOOLS_DOCKER_MODE=1")
	c.run(false, "run", "--on", "builder", "here").failed(3, "remote_command_unsupported/unsupported_platform")
	c.env = c.env[:len(c.env)-1]
	if n := c.used(); n != 0 {
		t.Fatalf("ssh was started %d times", n)
	}
	details := c.run(false, "run", "--on", "builder", "tool").failed(3, "requirements_failed/requirements_failed")
	if host := details["facts"].(map[string]any)["remote_host"]; host != "builder" {
		t.Fatalf("the host is %v", host)
	}
}

// TestWhatARunBringsBack covers files, outputs, Git and what changed on both
// computers.
func TestWhatARunBringsBack(t *testing.T) {
	c := newComputers(t)
	c.used()
	c.run(false, "run", "build").failed(3, "remote_input_missing/no_input")
	if n := c.used(); n > 1 {
		t.Fatalf("ssh was started %d times", n)
	}
	c.write("certs/key", "key\n")
	c.write("made", "")
	c.git("add", "made")
	c.run(true, "run", "build").expect(0, "", "Running build on builder. Sent 5 files.\nReceived 1 changed file, branch main, tag built and dist from builder.\n")
	if c.read("made") != "made\n" || c.read("dist/out") != "key\n" || c.git("log", "-1", "--format=%s", "built") != "chore: there" || c.git("status", "--short") != "" {
		t.Fatalf("%q %q\n%s", c.read("made"), c.read("dist/out"), c.git("status"))
	}
	// Both computers change a file and the branch.
	edit := fmt.Sprintf("until [ -e %q ]; do sleep 0.05; done; echo there > text; git -c user.name=b -c user.email=b@x commit -qam 'chore: theirs'; exit ", filepath.Join(c.root, "go"))
	for code, want := range map[string]int{"0": 3, "9": 9} {
		command := c.command(false, "run", "--", "sh", "-c", "echo up; "+edit+code)
		var other bytes.Buffer
		command.Stderr = &other
		output, err := command.StdoutPipe()
		if err == nil {
			err = command.Start()
		}
		if err == nil {
			_, err = output.Read(make([]byte, 10))
		}
		if err != nil {
			t.Fatal(err)
		}
		c.write("text", "mine"+code+"\n")
		c.git("commit", "-qam", "chore: mine")
		if err := os.WriteFile(filepath.Join(c.root, "go"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		_ = command.Wait()
		details := answer{t, command.ProcessState.ExitCode(), "", other.String()}.failed(want, "remote_changes_kept/changed_on_both_sides")
		_ = os.Remove(filepath.Join(c.root, "go"))
		saved := map[string]string{}
		for _, item := range details["facts"].(map[string]any)["remote_kept"].([]any) {
			item := item.(map[string]any)
			saved[item["name"].(string)], _ = item["saved"].(string)
		}
		if text, _ := os.ReadFile(saved["text"]); string(text) != "there\n" || c.read("text") != "mine"+code+"\n" {
			t.Fatalf("%v: %q and %q", saved, text, c.read("text"))
		}
		if c.git("log", "-1", "--format=%s", saved["refs/heads/main"]) != "chore: theirs" || c.git("log", "-1", "--format=%s") != "chore: mine" {
			t.Fatal(saved)
		}
	}
	// The next run has the state of this computer again.
	c.run(false, "run", "--", "cat", "text").expect(0, c.read("text"), "")
}

// TestFolderWithoutGit has to be told what stays here.
func TestFolderWithoutGit(t *testing.T) {
	c := newComputers(t)
	if err := os.RemoveAll(filepath.Join(c.folder, ".git")); err != nil {
		t.Fatal(err)
	}
	c.used()
	details := c.run(false, "run", "where").failed(3, "remote_exclude_missing/no_repository")
	if host := details["facts"].(map[string]any)["remote_host"]; host != "builder" {
		t.Fatalf("the host is %q", host)
	}
	if n := c.used(); n != 0 {
		t.Fatalf("ssh was started %d times", n)
	}
	c.write("devtools.toml", strings.Replace(remoteSettings, "[remote]\n", "[remote]\nexclude = [\"text\"]\n", 1))
	c.run(false, "run", "--", "ls", "-A").expect(0, ".gitignore\ndevtools.toml\n", "")
}

// TestHostsThatFail uses the next place only when there is no connection.
func TestHostsThatFail(t *testing.T) {
	c := newComputers(t)
	c.env = append(c.env, "SPARE_HOST="+c.server.Address+" ")
	c.run(false, "run", "only").failed(3, "remote_host_missing/host_variable")
	c.env[len(c.env)-1] = "SPARE_HOST=spare.invalid"
	c.reach("connect to host builder port 22: Connection refused")
	c.run(true, "run", "where").expect(7, "here\n", "builder cannot be reached: ssh: connect to host builder port 22: Connection refused. Running where here.\nproblem\n")
	c.run(false, "run", "--on", "builder", "where").failed(3, "remote_unreachable/no_connection")
	c.run(false, "run", "only").failed(3, "remote_unreachable/no_connection")
	c.reach("builder: Permission denied (publickey).")
	c.run(false, "run", "where").failed(3, "remote_login_failed/login")
	// A host that is off is not waited for again. Another process looks for it.
	c.reach("connect to host builder port 22: Connection timed out")
	c.used()
	for range 2 {
		c.run(true, "run", "where").expect(7, "here\n", "builder did not answer. Running where here.\nproblem\n")
	}
	c.until("nothing looked for the host", func() bool { return c.used() > 0 })
	c.reach("")
	c.until("the host is not used again", func() bool { return c.run(true, "run", "where").output == "there\n" })
}

// TestRunsWithoutTheirDevtools leaves commands on the host by ending devtools
// here, and gets their results later.
func TestRunsWithoutTheirDevtools(t *testing.T) {
	c := newComputers(t)
	// left starts a command, waits for its first output and ends devtools.
	left := func(script string, signal syscall.Signal) answer {
		t.Helper()
		command := c.command(false, "run", "--on", "builder", "--", "sh", "-c", "echo up; "+script)
		var other bytes.Buffer
		command.Stderr = &other
		output, err := command.StdoutPipe()
		if err == nil {
			err = command.Start()
		}
		if err == nil {
			_, err = output.Read(make([]byte, 10))
		}
		if err != nil {
			_ = command.Wait()
			t.Fatalf("%v\n%s", err, other.String())
		}
		if signal != syscall.SIGKILL {
			c.reach("connect to host builder port 22: Connection refused")
			c.used()
			c.server.Break()
			c.until("devtools did not connect again", func() bool { return c.used() > 0 })
		}
		if err := command.Process.Signal(signal); err != nil {
			t.Fatal(err)
		}
		_ = command.Wait()
		c.reach("")
		return answer{t, command.ProcessState.ExitCode(), "", other.String()}
	}
	end := filepath.Join(c.root, "end")
	slow := fmt.Sprintf("until [ -e %q ]; do sleep 0.05; done; echo over; echo new > new; exit 4", end)
	finish := func() {
		t.Helper()
		if err := os.WriteFile(end, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	c.run(false, "remote", "attach").failed(3, "remote_run_not_found/no_run")
	c.run(false, "remote", "stop").failed(3, "remote_run_not_found/no_run")

	// The next run brings the result of an earlier one that ended.
	left("echo first > first; exit 5", syscall.SIGKILL)
	c.until("the command did not end", func() bool {
		records, _ := filepath.Glob(filepath.Join(c.server.Home, remote.Home, "runs", "*", "record.json"))
		return slices.ContainsFunc(records, func(file string) bool {
			text, _ := os.ReadFile(file)
			return bytes.Contains(text, []byte(`"ended":true`))
		})
	})
	c.run(true, "run", "--", "cat", "first").expect(0, "first\n", "Received the result of the earlier sh on builder: exit code 5, 1 changed file.\nRunning cat on builder.\n")

	// The suggested command follows one that still runs.
	details := left(slow, syscall.SIGINT).failed(130, "canceled/detached")
	finish()
	if got := c.follow(details); got.code != 4 || !strings.HasSuffix(got.output, "over\n") || c.read("new") != "new\n" {
		t.Fatalf("%+v %q", got, c.read("new"))
	}
	_ = os.Remove(end)

	// With several, the user chooses.
	left(slow, syscall.SIGKILL)
	details = left(slow, syscall.SIGINT).failed(130, "canceled/detached")
	facts := c.run(false, "remote", "stop").failed(2, "invalid_argument/invalid_value")["facts"].(map[string]any)
	runs, _ := facts["remote_runs"].([]any)
	if len(runs) != 2 || runs[0].(map[string]any)["command"] != "sh" || runs[0].(map[string]any)["host"] != "builder" {
		t.Fatal(facts)
	}
	other := runs[1].(map[string]any)["id"].(string)
	if output := c.complete("remote", "stop", ""); !strings.Contains(output, other+"\n") {
		t.Fatalf("%q", output)
	}
	var stopped struct {
		Data struct {
			Changed bool
			Item    map[string]string
		}
	}
	if got := c.run(false, "remote", "stop", other); json.Unmarshal([]byte(got.output), &stopped) != nil || !stopped.Data.Changed || stopped.Data.Item["id"] != other {
		t.Fatalf("%+v", got)
	}
	finish()
	if got := c.follow(details); got.code != 4 {
		t.Fatalf("%+v", got)
	}
	c.run(false, "remote", "attach").failed(3, "remote_run_not_found/no_run")
}

// TestValuesOnAHost gives values to commands, and hides the secret ones.
func TestValuesOnAHost(t *testing.T) {
	c := newComputers(t)
	c.devtools(secret, "secret", "set", "TOKEN", "--stdin")
	c.run(false, "run", "secret").expect(0, "[REDACTED]\ninner [REDACTED] there\n", "")
	// A run inside another one chooses its own place.
	c.run(false, "run", "--on", "local", "secret").expect(0, "[REDACTED]\ninner [REDACTED] there\n", "")
	c.run(false, "run", "--output", "raw", "inner").expect(0, "inner "+secret+" there\n", "")
	c.devtools("", "vault", "lock")
	c.used()
	c.run(false, "run", "inner").failed(3, "vault_locked/vault_locked")
	if n := c.used(); n != 0 {
		t.Fatalf("ssh was started %d times", n)
	}
}

// TestRemoteCheck tells which hosts are ready.
func TestRemoteCheck(t *testing.T) {
	c := newComputers(t)
	// Git is found like a run finds it, which does not need the login for that.
	if err := os.WriteFile(filepath.Join(c.server.Home, ".profile"), []byte("PATH=/nowhere\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Data struct {
			Items []struct {
				Name, State, OS, Git string
			}
		}
	}
	if answer := c.run(false, "remote", "check"); answer.code != 0 || json.Unmarshal([]byte(answer.output), &got) != nil {
		t.Fatalf("%+v", answer)
	}
	items := got.Data.Items
	if len(items) != 2 || items[0].State != "ready" || items[0].Git == "" || items[1].Name != "spare" || items[1].State != "not_set" {
		t.Fatalf("%+v", items)
	}
	c.run(false, "remote", "check", "spare").failed(3, "remote_host_missing/host_variable")
	c.run(false, "remote", "check", "nowhere").failed(2, "invalid_argument/invalid_value")
	c.reach("connect to host builder port 22: Connection refused")
	c.run(false, "remote", "check").failed(3, "remote_unreachable/no_connection")
	if output := c.complete("run", "--on", ""); output != "builder\nlocal\nspare\n" {
		t.Fatalf("%q", output)
	}
}
