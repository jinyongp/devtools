package gitsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// git runs the Git program without the hooks, prompts and background work that
// the user configured.
type git struct {
	path string
	env  []string
	// search is the search path for the programs that Git starts.
	search string
	// version is how it calls itself.
	version string
}

// Missing tells why there is no usable Git on a side.
type Missing string

func (m Missing) Error() string { return string(m) }

// oldest is the first version with everything that is used here.
var oldest = [2]int{2, 25}

// findGit looks for Git in the search path of this process, and then in the one
// that other returns.
func findGit(ctx context.Context, other func() string) (*git, error) {
	g, err := gitIn(ctx, os.Getenv("PATH"))
	if missing := Missing(""); other == nil || !errors.As(err, &missing) {
		return g, err
	}
	if path := other(); path != "" {
		return gitIn(ctx, path)
	}
	return nil, err
}

func gitIn(ctx context.Context, search string) (*git, error) {
	path := ""
	for _, found := range programs(search, "git") {
		// Without the developer tools, this program of macOS only opens a window
		// that offers to install them.
		if runtime.GOOS == "darwin" && found == "/usr/bin/git" && exec.CommandContext(ctx, "/usr/bin/xcode-select", "-p").Run() != nil {
			continue
		}
		path = found
		break
	}
	if path == "" {
		return nil, Missing("Git is not installed")
	}
	g := &git{path: path, search: search, env: gitEnvironment(append(os.Environ(), "PATH="+search))}
	output, err := run(ctx, g.command(ctx, "", "version"), nil)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, Missing("Git does not start")
	}
	version := strings.TrimPrefix(strings.TrimSpace(string(output)), "git version ")
	if major, minor := versionOf(version); major < oldest[0] || major == oldest[0] && minor < oldest[1] {
		return nil, Missing(fmt.Sprintf("Git %s is too old, %d.%d or newer is needed", version, oldest[0], oldest[1]))
	}
	g.version = version
	return g, nil
}

// Version returns the version of the Git that this process finds, or Missing.
func Version(ctx context.Context) (string, error) {
	g, err := findGit(ctx, nil)
	if err != nil {
		return "", err
	}
	return g.version, nil
}

// programs returns the files with a name in a search path.
func programs(search, name string) []string {
	found := []string{}
	for _, directory := range filepath.SplitList(search) {
		if path, err := exec.LookPath(filepath.Join(directory, name)); err == nil && filepath.IsAbs(path) {
			found = append(found, path)
		}
	}
	return found
}

func versionOf(text string) (major, minor int) {
	first, rest, _ := strings.Cut(text, ".")
	second, _, _ := strings.Cut(rest, ".")
	major, _ = strconv.Atoi(first)
	minor, _ = strconv.Atoi(second)
	return major, minor
}

// gitEnvironment removes the variables that lead Git to another repository, as
// they are set when a hook started this process. Its configuration stays.
func gitEnvironment(parent []string) []string {
	result := make([]string, 0, len(parent)+8)
	for _, item := range parent {
		name, _, _ := strings.Cut(item, "=")
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
		}
		if strings.HasPrefix(name, "GIT_") && !strings.HasPrefix(name, "GIT_CONFIG") && name != "GIT_EXEC_PATH" {
			continue
		}
		result = append(result, item)
	}
	return append(result,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
		// Objects that a partial clone left out are not downloaded.
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"LC_ALL=C",
	)
}

// command prepares Git for a directory. Each part of an exchange is short or
// ends with its connection, so an interrupted one is asked to clean up.
func (g *git) command(ctx context.Context, directory string, arguments ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, g.path, append([]string{
		// Hooks can be files or, since Git 2.54, settings. Git LFS creates missing
		// ones, but nothing can be below a file.
		"-c", "core.hooksPath=" + g.path, "-c", "hook.reference-transaction.enabled=false",
		"-c", "hook.post-index-change.enabled=false", "-c", "hook.pre-auto-gc.enabled=false", "-c", "core.fsmonitor=false",
		// Another Git command can hold a lock for a moment.
		"-c", "core.filesRefLockTimeout=1000", "-c", "core.packedRefsTimeout=1000", "-c", "reftable.lockTimeout=1000",
	}, arguments...)...)
	command.Dir, command.Env = directory, g.env
	if directory != "" {
		// A damaged .git entry must not lead to the repository around it.
		command.Env = append(command.Env[:len(command.Env):len(command.Env)], "GIT_CEILING_DIRECTORIES="+filepath.Dir(directory))
	}
	if runtime.GOOS != "windows" {
		command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	}
	command.WaitDelay = 5 * time.Second
	return command
}

func run(ctx context.Context, command *exec.Cmd, input []byte) ([]byte, error) {
	command.Stdin = bytes.NewReader(input)
	output, err := command.Output()
	return output, gitError(ctx, err, nil)
}

// gitFailure is an error that Git reported.
type gitFailure struct {
	message string
	code    int
}

func (e *gitFailure) Error() string { return "Git: " + e.message }

// gitError keeps the last line that Git wrote, which tells the reason.
func gitError(ctx context.Context, err error, problem []byte) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	failure := &gitFailure{message: err.Error(), code: -1}
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		failure.code = exit.ExitCode()
		if problem == nil {
			problem = exit.Stderr
		}
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(problem)), "\n") {
		line = strings.TrimSpace(line)
		for _, kind := range []string{"fatal: ", "error: "} {
			if text, found := strings.CutPrefix(line, kind); found {
				failure.message = text
			}
		}
	}
	return failure
}
