// Package dockerlaunch is the launcher Docker mode puts in front of a
// service that receives profile values. The control service mounts the
// Devtools binary read-only into the container and runs it as the entrypoint
// with the container's original command. The launcher reads the values from
// stdin, writes the secret files into the container's tmpfs, drops to the
// declared user, and replaces itself with the original command. Values
// therefore never appear in the container's creation settings, and a
// launcher that does not receive the complete input never starts the app.
package dockerlaunch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
)

// Command is the hidden argument that selects the launcher.
const Command = "__docker-launch"

// Format is the payload version both sides speak.
const Format = 1

// MaxPayload bounds what the launcher reads from stdin.
const MaxPayload = 8 << 20

// Ready is the line the launcher writes to stdout once it holds the complete
// input and wrote every file; the control service waits for it.
const Ready = "devtools launcher: input delivered"

// Failed starts the line the launcher writes before it exits without
// starting the command.
const Failed = "devtools launcher: "

// ExitCode is the launcher's exit status when it does not start the command.
const ExitCode = 125

// Payload is what the control service writes to the launcher's stdin.
type Payload struct {
	Format int `json:"format"`
	// Env holds KEY=VALUE pairs laid over the container environment.
	Env   []string `json:"env"`
	Files []File   `json:"files"`
}

// Input is what the devtools service prepares for one service: the payload,
// the value-free version of the values it holds, and the secret values a
// log shown by Devtools masks. It travels only over the control channel and
// is never written to the controller records.
type Input struct {
	Version  string    `json:"version"`
	Select   Selection `json:"select"`
	Env      []string  `json:"env,omitempty"`
	Files    []File    `json:"files,omitempty"`
	Patterns [][]byte  `json:"patterns,omitempty"`
	// Sources names, by Compose secret, the stored value each file holds:
	// its identity and version, never the value.
	Sources map[string]string `json:"sources,omitempty"`
	// Proxies are the public addresses, by proxy name, the service's
	// bindings were made from.
	Proxies map[string]string `json:"proxies,omitempty"`
}

// Selection names, without values, the env and bundle an input was read
// with, and the options the user gave to choose them.
type Selection struct {
	Env    string   `json:"env,omitempty"`
	Bundle string   `json:"bundle,omitempty"`
	Args   []string `json:"args,omitempty"`
	// Inject is set when an explicit --env asked for the values of a
	// command that does not inject them by itself.
	Inject bool `json:"inject,omitempty"`
}

// Encoded is how many bytes this input takes in a request, with the
// patterns that mask its output.
func (i Input) Encoded() int {
	data, err := json.Marshal(i)
	if err != nil {
		return MaxPayload + 1
	}
	defer clear(data)
	return len(data)
}

// Size is how many bytes the launcher reads for this input.
func (i Input) Size() int {
	data, err := json.Marshal(i.Payload())
	if err != nil {
		return MaxPayload + 1
	}
	defer clear(data)
	return len(data)
}

// Payload is the launcher's share of the input.
func (i Input) Payload() Payload {
	return Payload{Format: Format, Env: i.Env, Files: i.Files}
}

// File is a secret file the launcher writes before the command starts.
// An owner of Inherit is the user or group the command runs as.
type File struct {
	Target  string `json:"target"`
	UID     int    `json:"uid"`
	GID     int    `json:"gid"`
	Mode    uint32 `json:"mode"`
	Content []byte `json:"content"`
}

// Inherit gives a secret file the owner the command runs as.
const Inherit = -1

// Options are the launcher arguments the control service puts in the
// container's entrypoint, ahead of the original command.
type Options struct {
	// User is the user the command runs as, in Docker's user[:group] form;
	// empty means root.
	User string
	// KeepHome keeps HOME from the container environment instead of the
	// user's home directory.
	KeepHome bool
	// DropCaps are capabilities the container has only for the launcher; the
	// command starts without them.
	DropCaps []string
	Argv     []string
}

// capabilities are the Linux numbers of those DropCaps may name.
var capabilities = map[string]uintptr{"CHOWN": 0, "DAC_OVERRIDE": 1, "KILL": 5, "SETGID": 6, "SETUID": 7, "SETPCAP": 8}

// Args renders options as the arguments after Command.
func Args(o Options) []string {
	args := []string{"--user=" + o.User}
	if o.KeepHome {
		args = append(args, "--keep-home")
	}
	if len(o.DropCaps) > 0 {
		args = append(args, "--drop-caps="+strings.Join(o.DropCaps, ","))
	}
	return append(append(args, "--"), o.Argv...)
}

// ParseArgs reads the arguments after Command.
func ParseArgs(args []string) (Options, error) {
	var o Options
	for i, arg := range args {
		switch {
		case arg == "--":
			o.Argv = args[i+1:]
			if len(o.Argv) == 0 {
				return o, errors.New("no command to start")
			}
			return o, nil
		case strings.HasPrefix(arg, "--user="):
			o.User = strings.TrimPrefix(arg, "--user=")
		case arg == "--keep-home":
			o.KeepHome = true
		case strings.HasPrefix(arg, "--drop-caps="):
			o.DropCaps = strings.Split(strings.TrimPrefix(arg, "--drop-caps="), ",")
			for _, name := range o.DropCaps {
				if _, ok := capabilities[name]; !ok {
					return o, fmt.Errorf("unknown capability %q", name)
				}
			}
		default:
			return o, fmt.Errorf("unknown argument %q", arg)
		}
	}
	return o, errors.New("no command to start")
}

// Validate checks the payload before anything is written.
func (p Payload) Validate() error {
	if p.Format != Format {
		return fmt.Errorf("input format %d is not %d", p.Format, Format)
	}
	for _, pair := range p.Env {
		key, _, ok := strings.Cut(pair, "=")
		if !ok || key == "" || strings.ContainsRune(pair, 0) {
			return errors.New("input holds an invalid environment entry")
		}
	}
	seen := map[string]bool{}
	for _, f := range p.Files {
		if !path.IsAbs(f.Target) || path.Clean(f.Target) != f.Target || f.Target == "/" {
			return fmt.Errorf("secret file target %q is not a clean absolute path", f.Target)
		}
		if seen[f.Target] {
			return fmt.Errorf("secret file target %s appears twice", f.Target)
		}
		seen[f.Target] = true
		if f.Mode > 0o777 || f.UID < Inherit || f.GID < Inherit {
			return fmt.Errorf("secret file %s has an invalid owner or mode", f.Target)
		}
	}
	return nil
}

// Read reads one payload from r, which ends when the control service closes
// stdin.
func Read(r io.Reader) (Payload, error) {
	var p Payload
	data, err := io.ReadAll(io.LimitReader(r, MaxPayload+1))
	if err != nil {
		return p, err
	}
	defer clear(data)
	if len(bytes.TrimSpace(data)) == 0 {
		return p, errors.New("no input arrived from the control service")
	}
	if len(data) > MaxPayload {
		return p, errors.New("the input is larger than the launcher accepts")
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, errors.New("the input from the control service is incomplete")
	}
	return p, p.Validate()
}

// Environ lays the payload over the container environment. HOME follows
// the user unless the container declared it.
func Environ(base, overlay []string, home string, keepHome bool) []string {
	values := map[string]string{}
	var order []string
	set := func(pair string) {
		key, value, _ := strings.Cut(pair, "=")
		if _, ok := values[key]; !ok {
			order = append(order, key)
		}
		values[key] = value
	}
	for _, pair := range base {
		set(pair)
	}
	if !keepHome {
		set("HOME=" + home)
	}
	for _, pair := range overlay {
		set(pair)
	}
	out := make([]string, 0, len(order))
	for _, key := range order {
		out = append(out, key+"="+values[key])
	}
	return out
}

// Account is the user a command runs as.
type Account struct {
	UID    int
	GID    int
	Groups []int
	Home   string
}

// Resolve finds the account for a Docker user[:group] spec in the
// container's passwd and group files, as the engine does: a numeric user
// without an entry runs with group 0 and home /, and a name must exist.
func Resolve(spec string, passwd, group []byte) (Account, error) {
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	if userPart == "" {
		userPart = "0"
	}
	account := Account{Home: "/"}
	name := ""
	found := false
	for _, line := range strings.Split(string(passwd), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) < 7 {
			continue
		}
		uid, err1 := strconv.Atoi(fields[2])
		gid, err2 := strconv.Atoi(fields[3])
		if err1 != nil || err2 != nil {
			continue
		}
		if fields[0] == userPart || fields[2] == userPart {
			name, found = fields[0], true
			account.UID, account.GID, account.Home = uid, gid, fields[5]
			break
		}
	}
	if !found {
		uid, err := strconv.Atoi(userPart)
		if err != nil || uid < 0 {
			return account, fmt.Errorf("user %s is not in the container's /etc/passwd", userPart)
		}
		account.UID = uid
	}
	if hasGroup {
		gid, err := strconv.Atoi(groupPart)
		if err != nil {
			gid = -1
			for _, line := range strings.Split(string(group), "\n") {
				fields := strings.Split(line, ":")
				if len(fields) >= 3 && fields[0] == groupPart {
					gid, _ = strconv.Atoi(fields[2])
					break
				}
			}
			if gid < 0 {
				return account, fmt.Errorf("group %s is not in the container's /etc/group", groupPart)
			}
		}
		account.GID = gid
	}
	// Like the engine, a user found by name or ID without an explicit group
	// gets the groups that list it as a member; nothing else adds groups.
	account.Groups = []int{}
	if name != "" && !hasGroup {
		for _, line := range strings.Split(string(group), "\n") {
			fields := strings.Split(line, ":")
			if len(fields) < 4 {
				continue
			}
			gid, err := strconv.Atoi(fields[2])
			if err != nil {
				continue
			}
			for _, member := range strings.Split(fields[3], ",") {
				if member == name {
					account.Groups = append(account.Groups, gid)
				}
			}
		}
	}
	return account, nil
}
