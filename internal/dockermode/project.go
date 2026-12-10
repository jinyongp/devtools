package dockermode

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/composeadapter"
	"github.com/jinyongp/devtools/internal/dockerspec"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/projectfile"
)

// Revision names what a request read: the devtools.toml bytes and the
// resolved Compose model, which already contains `.env` interpolation and
// `env_file` contents.
type Revision struct {
	Config string `json:"config"`
	Model  string `json:"model"`
}

// ManagedCommand is a devtools.toml command whose target is a Compose
// service, with the inputs it selects.
type ManagedCommand struct {
	Name    string   `json:"name"`
	Service string   `json:"service"`
	Env     string   `json:"env,omitempty"`
	Bundle  string   `json:"bundle,omitempty"`
	Vars    []string `json:"vars"`
	Secrets []string `json:"secrets"`
}

// Snapshot is one fresh read of the mounted checkout. Nothing is cached:
// every request reads the files again, so a host editor's atomic replace is
// visible to the next request without recreating a service.
type Snapshot struct {
	Project  string           `json:"project"`
	Revision Revision         `json:"revision"`
	Commands []ManagedCommand `json:"commands"`
	// Model and Config are what the read produced, for preparing requests.
	Model  *composeadapter.Model `json:"-"`
	Config project.Context       `json:"-"`
}

// ComposeCLI runs the Compose CLI pinned in the image.
func ComposeCLI(ctx context.Context, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "docker", args...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	// A plugin child that keeps the pipes open must not outlive the bound.
	command.WaitDelay = 2 * time.Second
	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// ReadProject reads devtools.toml and the managed Compose model from root
// and checks that the image user can read every file they name. exec is the
// in-container command prefix for guidance, such as
// `docker compose -p <project> exec devtools dvt`.
func ReadProject(ctx context.Context, run composeadapter.Runner, root, name string, exec []string) (Snapshot, *Condition) {
	if c := CheckWorkspace(root, nil); c != nil {
		if c.Code == "workspace_missing" {
			c.Next = []string{"docker", "compose", "-p", name, "up", "-d", "--wait"}
		}
		return Snapshot{}, c
	}
	check := append(append([]string{}, exec...), "docker", "serve", "check")
	file, e := projectfile.Read(filepath.Join(root, project.Filename))
	if e != nil {
		return Snapshot{}, &Condition{Code: "config_unreadable", Message: project.Filename + " cannot be read: " + oneLine(e.Message), Next: check}
	}
	document, e := project.ParseDocument(file.Bytes, file.Path, root)
	if e != nil {
		return Snapshot{}, &Condition{Code: "config_invalid", Message: project.Filename + " is not valid: " + oneLine(e.Message), Next: append(append([]string{}, exec...), "config", "check")}
	}
	model, err := composeadapter.Load(ctx, run, root, name)
	if err != nil {
		return Snapshot{}, ComposeFailure(root, err.Error())
	}
	config := document.Context
	if rejections := model.Check(config); len(rejections) > 0 {
		return Snapshot{}, &Condition{Code: "compose_rejected", Message: rejections[0].Error(), Detected: fmt.Sprintf("%d rejected field(s)", len(rejections)), Next: check}
	}
	snapshot := Snapshot{Project: model.Name, Revision: Revision{Config: "sha256:" + file.Revision, Model: model.Hash}, Commands: []ManagedCommand{}, Model: model, Config: config}
	targets := composeadapter.Targets(config)
	names := make([]string, 0, len(config.Commands))
	for commandName, command := range config.Commands {
		if command.Compose != nil {
			names = append(names, commandName)
		}
	}
	sort.Strings(names)
	var watched []string
	for _, commandName := range names {
		command := config.Commands[commandName]
		managed := ManagedCommand{Name: commandName, Service: command.Compose.Service, Env: command.Env, Bundle: command.Bundle, Vars: append([]string{}, command.Vars...), Secrets: append([]string{}, command.Secs...)}
		if targets[command.Compose.Service] == commandName {
			spec, rejections := model.Spec(config, commandName, dockerspec.KindService)
			if len(rejections) == 0 {
				for _, secret := range spec.Secrets {
					if secret.Vault != "" && !contains(managed.Secrets, secret.Vault) {
						managed.Secrets = append(managed.Secrets, secret.Vault)
					}
				}
				for _, sync := range spec.Sync {
					watched = append(watched, sync.Path)
				}
			}
		}
		sort.Strings(managed.Secrets)
		snapshot.Commands = append(snapshot.Commands, managed)
	}
	if c := CheckWorkspace(root, watched); c != nil {
		return Snapshot{}, c
	}
	return snapshot, nil
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
