package remoterun

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/gitsync"
	"github.com/jinyongp/devtools/internal/wire"
)

// Inspection is what a host tells about itself before a command runs there.
type Inspection struct {
	// Git is the version of Git there, and MissingGit why no Git state is sent.
	Git, MissingGit string
	// Left are variables that name something which exists only here.
	Left []string
	// Ends is set when the system there ends a command with its connection.
	Ends bool
	// Failure tells why a command cannot start there.
	Failure *failure
}

// inspection is the question.
type inspection struct {
	Environment []Variable
	Roots       []string
}

// inspect answers Inspect.
func (h *host) inspect(stream io.ReadWriter) {
	s := wire.New(stream)
	question := inspection{}
	if s.Receive(&question) != nil {
		return
	}
	answer, err := h.look()
	if err != nil {
		answer.Failure = failureOf(unheld(err))
	}
	_, answer.Left = received(question.Environment, question.Roots, "")
	answer.Ends = endsSessions(h.ctx)
	_ = errors.Join(s.Send(answer), s.Flush())
}

// look starts a login shell like a command does and looks around in it.
func (h *host) look() (Inspection, error) {
	answer := Inspection{}
	ctx, cancel := context.WithTimeout(h.ctx, startWait)
	defer cancel()
	shell := loginShell()
	command := exec.CommandContext(ctx, shell)
	command.Args = append(loginArguments(shell), "-c", `exec "$`+programVariable+`" __remote look`)
	command.Env = append(os.Environ(), programVariable+"="+h.program)
	var err error
	if command.Dir, err = os.UserHomeDir(); err != nil {
		return answer, err
	}
	output, err := command.Output()
	if err != nil {
		if h.ctx.Err() == nil && ctx.Err() != nil {
			err = errors.New("the login shell did not finish within " + startWait.String())
		}
		return answer, err
	}
	// The shell can print something first.
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &answer); err != nil || answer.MissingGit == "" {
		return answer, err
	}
	// An exchange also uses a Git that only this process finds.
	if version, err := gitsync.Version(ctx); err == nil {
		answer.Git, answer.MissingGit = version, ""
	}
	return answer, nil
}

// around prints what look wants to know.
func around(ctx context.Context, out io.Writer) error {
	answer := Inspection{}
	version, err := gitsync.Version(ctx)
	if missing := gitsync.Missing(""); errors.As(err, &missing) {
		answer.MissingGit = missing.Error()
	} else if err != nil {
		return err
	}
	answer.Git = version
	return json.NewEncoder(out).Encode(answer)
}

func loginShell() string {
	if shell := os.Getenv("SHELL"); shell != "" {
		return shell
	}
	return "/bin/sh"
}

// endsSessions reports whether systemd ends what a login leaves behind.
func endsSessions(ctx context.Context) bool {
	path, err := exec.LookPath("loginctl")
	if err != nil || !filepath.IsAbs(path) {
		return false
	}
	// Without a session, it shows the settings of the service.
	output, err := exec.CommandContext(ctx, path, "show-session", "--property=KillUserProcesses", "--property=KillOnlyUsers", "--property=KillExcludeUsers").Output()
	if err != nil {
		return false
	}
	settings := map[string]string{}
	for line := range strings.Lines(string(output)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		settings[name] = value
	}
	name := ""
	if current, err := user.Current(); err == nil {
		name = current.Username
	}
	only := strings.Fields(settings["KillOnlyUsers"])
	return settings["KillUserProcesses"] == "yes" && !slices.Contains(strings.Fields(settings["KillExcludeUsers"]), name) && (len(only) == 0 || slices.Contains(only, name))
}
