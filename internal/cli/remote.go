package cli

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/remoterun"
)

// runPlace is a computer that can run a command.
type runPlace struct {
	name string
	// address is what ssh gets, empty for this computer.
	address string
}

func (p runPlace) here() bool { return p.address == "" }

const (
	remoteRunPattern = "^[0-9a-f]{32}$"
	// RemoteProbeCommand starts RunRemoteProbe.
	RemoteProbeCommand = "__remote-probe"
)

func (a *App) registerRemote() {
	directory := Option{Name: "dir", Default: ".", MinLength: 1, Description: "Project directory."}
	run := Argument{Name: "id", Pattern: remoteRunPattern, Completion: completeRemoteRun}
	a.commands = append(a.commands, Command{
		Name:        "remote check",
		Description: "Connect to the hosts of [remote.hosts] and report whether commands can run there. Omission checks all of them.",
		Arguments:   []Argument{{Name: "host", Pattern: project.ProfilePattern, Completion: completeRemoteHost}},
		Options:     []Option{directory},
		Output: func() map[string]any {
			return object(map[string]any{"items": arraySchema(object(map[string]any{
				"name": stringSchema(), "host_env": stringSchema(), "state": map[string]any{"enum": []string{"ready", "not_set"}},
				"os": stringSchema(), "arch": stringSchema(), "git": stringSchema(), "git_problem": stringSchema(),
				"connect_ms": map[string]any{"type": "integer", "minimum": 0}, "survives_disconnect": boolSchema(),
				"omitted_variables": arraySchema(stringSchema()),
			}, "name", "host_env", "state"))}, "items")
		},
		Run: a.checkRemote,
	}, Command{
		Name:        "remote attach",
		Description: "Follow a command on another computer whose result did not arrive here, and get its output, exit code and files.",
		Arguments:   []Argument{run},
		Options:     []Option{directory},
		OutputMode:  OutputPassthrough,
		Run:         a.attachRemote,
	}, Command{
		Name:        "remote stop",
		Description: "Stop a command on another computer and drop its result. Files that it changed stay there.",
		Arguments:   []Argument{run},
		Options:     []Option{directory},
		Output: func() map[string]any {
			return changedItemOutput(object(map[string]any{"id": stringSchema(), "command": stringSchema(), "host": stringSchema()}, "id", "command", "host"))
		},
		Run: a.stopRemote,
	})
}

// commandLabel is how messages call a command.
func commandLabel(name string, arguments []string) string {
	if name == "" && len(arguments) > 0 {
		return filepath.Base(arguments[0])
	}
	return name
}

// runPlaces returns where a command can run, in the order in which it is tried.
// Nothing follows this computer.
func (a *App) runPlaces(command execution.Command, request Request) ([]runPlace, *protocol.Error) {
	here := runPlace{name: project.Local}
	// What a command starts on a host stays there.
	if remoterun.Inside() {
		return []runPlace{here}, nil
	}
	definition, hosts := command.Project.Commands[command.Name], map[string]project.RemoteHost{}
	if command.Project.Remote != nil {
		hosts = command.Project.Remote.Hosts
	}
	names := command.Project.Places(definition)
	on, explicit := request.Options["on"]
	if explicit {
		names = []string{on}
	}
	supported := runtime.GOOS != "windows" && !dockerMode()
	label := commandLabel(command.Name, command.Exec)
	places, unset := []runPlace{}, ""
	for _, name := range names {
		if name == project.Local {
			places = append(places, here)
			break
		}
		host, known := hosts[name]
		if !known {
			return nil, unknownPlace(name, hosts)
		}
		if explicit && !definition.Movable() {
			return nil, remoteFailure(command, name, "remote_command_unsupported", "needs_this_computer",
				fmt.Sprintf("%s uses serve, bind or compose, which only work on this computer.", label),
				protocol.LocalAction([]string{"devtools", "run", command.Name}, nil, "Run it here.", "system_write").Remedy(command.Invocation))
		}
		if !supported {
			continue
		}
		address := os.Getenv(host.HostEnv)
		if address == "" && !explicit {
			if unset == "" {
				unset = name
			}
			continue
		}
		if err := remote.CheckAddress(address); err != nil {
			return nil, missingHost(command, name, host.HostEnv, address != "")
		}
		places = append(places, runPlace{name: name, address: address})
	}
	switch {
	case len(places) > 0:
	case !supported:
		return nil, unsupportedPlatform(command, names[0])
	default:
		return nil, missingHost(command, unset, hosts[unset].HostEnv, false)
	}
	if !places[0].here() {
		for _, option := range []string{"replace", "proxy", "no-proxy"} {
			if _, given := request.Options[option]; given {
				return nil, argumentError(fmt.Sprintf("--%s only works on this computer, but %s runs on %s. Add --on local to run it here.", option, label, places[0].name), option)
			}
		}
	}
	return places, nil
}

func unsupportedPlatform(command execution.Command, host string) *protocol.Error {
	message, next := "devtools for Windows cannot run commands on another computer.", "Run it in WSL, or here with --on local."
	if dockerMode() {
		message, next = "Docker mode cannot run commands on another computer.", "Run it with the devtools that is installed outside the container."
	}
	return remoteFailure(command, host, "remote_command_unsupported", "unsupported_platform", message, manual(next, "system_write", nil))
}

func unknownPlace(name string, hosts map[string]project.RemoteHost) *protocol.Error {
	known := append([]string{project.Local}, slices.Sorted(maps.Keys(hosts))...)
	failure := argumentError(fmt.Sprintf("%q is not a place of this project. Use %s.", name, strings.Join(known, " or ")), "on")
	failure.Details["facts"] = map[string]any{"field": "on", "allowed": known}
	return failure
}

func missingHost(command execution.Command, name, variable string, set bool) *protocol.Error {
	message := fmt.Sprintf("%s is not set up on this computer. %s is empty.", name, variable)
	if set {
		message = fmt.Sprintf("The value of %s does not name a host.", variable)
	}
	return remoteFailure(command, name, "remote_host_missing", "host_variable", message,
		manual(fmt.Sprintf("Set %s to a host, user@host or an alias of ~/.ssh/config, then run this again.", variable), "system_write", nil))
}

// remoteFailure tells why a command does not run on another computer. Nothing
// changed yet.
func remoteFailure(command execution.Command, host, code, reason, message string, remedies ...protocol.Remedy) *protocol.Error {
	if remedies == nil {
		remedies = []protocol.Remedy{}
	}
	return protocol.NewError(code, message, 3, map[string]any{
		"reason": reason, "retry": "after_dependency_change", "effects": "none", "target": command.Diagnostic("foreground").Target(),
		"facts": map[string]any{"remote_host": host}, "remedies": remedies,
	})
}
