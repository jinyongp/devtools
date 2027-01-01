package project

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jinyongp/devtools/internal/foldersync"
)

// Local is the place of every command without a run_on.
const Local = "local"

// Remote tells where commands run and what goes there.
type Remote struct {
	// RunOn lists places in the order in which they are tried.
	RunOn []string `toml:"run_on,omitempty" json:"run_on,omitempty"`
	// Exclude has patterns of files that stay here. It is nil when the file does
	// not have it, which is not the same as an empty list.
	Exclude []string              `toml:"exclude" json:"exclude"`
	Hosts   map[string]RemoteHost `toml:"hosts,omitempty" json:"hosts,omitempty"`
}

// RemoteHost is another computer. Its address is different for each user and
// comes from the environment only, so that a repository cannot send files and
// values to a server of its choice.
type RemoteHost struct {
	HostEnv string `toml:"host_env" json:"host_env"`
}

// Places returns where a command can run, in the order in which it is tried.
func (p Context) Places(c Command) []string {
	switch {
	case len(c.RunOn) > 0:
		return slices.Clone(c.RunOn)
	case p.Remote == nil || len(p.Remote.RunOn) == 0 || !c.Movable():
		return []string{Local}
	}
	return slices.Clone(p.Remote.RunOn)
}

// Movable reports whether a command can run on another computer. Ports and
// containers belong to this one.
func (c Command) Movable() bool { return len(c.Serve) == 0 && len(c.Bind) == 0 && !c.Docker() }

// FolderPath cleans a path below the directory of devtools.toml.
func FolderPath(path string) string { return strings.TrimSuffix(path, "/") }

func validateRemote(config Config, add func(reason string, source []string, message string)) {
	hosts := map[string]RemoteHost{}
	if config.Remote != nil {
		hosts = config.Remote.Hosts
	}
	places := func(path, list []string) {
		for i, name := range list {
			if _, found := hosts[name]; !found && name != Local {
				add("invalid_reference", append(path, strconv.Itoa(i)), fmt.Sprintf("%q is not a place. Use local or a name from [remote.hosts].", name))
			}
		}
	}
	if config.Remote != nil {
		places([]string{"remote", "run_on"}, config.Remote.RunOn)
		for i, pattern := range config.Remote.Exclude {
			if strings.ContainsAny(pattern, "\n\r") {
				add("invalid_value", []string{"remote", "exclude", strconv.Itoa(i)}, "An exclude pattern must be on one line.")
			}
		}
		for _, name := range sortedKeys(hosts) {
			if name == Local {
				add("invalid_value", []string{"remote", "hosts", name}, "The name local means this computer. Choose another name for the host.")
			}
		}
	}
	for _, name := range sortedKeys(config.Commands) {
		command := config.Commands[name]
		path := func(field string) []string { return []string{"commands", name, field} }
		places(path("run_on"), command.RunOn)
		if !command.Movable() && slices.ContainsFunc(command.RunOn, func(place string) bool { return place != Local }) {
			add("invalid_value", path("run_on"), "A command with serve, bind or compose runs on this computer only. Remove the other places.")
		}
		for field, list := range map[string][]string{"inputs": command.Inputs, "outputs": command.Outputs} {
			for i, item := range list {
				if !foldersync.ValidPath(FolderPath(item)) {
					add("invalid_value", append(path(field), strconv.Itoa(i)), fmt.Sprintf("Use a path below the directory of %s, without .. and .git.", Filename))
				}
			}
		}
	}
}
