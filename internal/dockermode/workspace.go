package dockermode

import (
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Workspace is where both Docker mode services mount the host checkout
// read-only.
const Workspace = "/workspace"

// composeFiles are the names Compose looks for in a project directory.
var composeFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml", "compose.override.yaml", "compose.override.yml", "docker-compose.override.yaml", "docker-compose.override.yml"}

// CheckWorkspace opens the files Docker mode reads from the checkout. The
// image runs as UID 1000, so a file only its host owner may read is
// unreadable here even though it works on the host.
func CheckWorkspace(root string, watched []string) *Condition {
	required := []string{"devtools.toml"}
	optional := append([]string{".env"}, composeFiles...)
	for _, name := range required {
		if c := readable(root, name, true); c != nil {
			return c
		}
	}
	for _, name := range optional {
		if c := readable(root, name, false); c != nil {
			return c
		}
	}
	for _, name := range watched {
		if c := readable(root, name, false); c != nil {
			return c
		}
	}
	return nil
}

func readable(root, name string, required bool) *Condition {
	path := filepath.Join(root, filepath.FromSlash(name))
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		if !required {
			return nil
		}
		// ReadProject adds the command that recreates the services with the
		// corrected mount.
		return &Condition{Code: "workspace_missing", Message: name + " is not in the mounted checkout; bind the project root to " + Workspace + " in compose.yaml, then recreate the services.", Detected: "missing"}
	}
	if err == nil {
		if info.IsDir() {
			_, err = os.ReadDir(path)
		} else {
			var file *os.File
			if file, err = os.Open(path); err == nil {
				_, err = file.Read(make([]byte, 1))
				if errors.Is(err, io.EOF) {
					err = nil
				}
				_ = file.Close()
			}
		}
	}
	if err != nil {
		return unreadable(root, name, oneLine(err.Error()))
	}
	return nil
}

// unreadable names the path whose permission blocks the read: the first
// directory on the way that other users may not search, or the file itself.
// Directories get X so they can be searched as well as listed.
func unreadable(root, name, detected string) *Condition {
	target, mode := name, "a+r"
	parts := strings.Split(filepath.ToSlash(name), "/")
	for i := 0; i < len(parts); i++ {
		parent := path.Join(parts[:i]...)
		if parent == "" {
			parent = "."
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(parent), parts[i])); errors.Is(err, os.ErrPermission) {
			target, mode = parent, "a+rX"
			break
		}
	}
	if target == name {
		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(name))); err == nil && info.IsDir() {
			mode = "a+rX"
		}
	}
	message := "The image user (UID 1000) cannot read " + name + "; allow other users to read it."
	if target != name {
		message = "The image user (UID 1000) cannot open " + name + " because other users may not enter " + target + "; allow them to."
	}
	return &Condition{Code: "workspace_unreadable", Message: message, Detected: detected, Next: []string{"chmod", mode, target}}
}

// Compose v5.1.3 reports `open <absolute path>: permission denied` for an
// unreadable Compose file or env_file.
var permissionDenied = regexp.MustCompile(`open (/.*?): permission denied`)

// ComposeFailure explains a failed `compose config` run. Compose reports an
// unreadable env_file or included file by path, which the model cannot list.
func ComposeFailure(root, output string) *Condition {
	if match := permissionDenied.FindStringSubmatch(output); match != nil {
		name := match[1]
		// Compose prints paths under the resolved project directory.
		bases := []string{root}
		if resolved, err := filepath.EvalSymlinks(root); err == nil && resolved != root {
			bases = append(bases, resolved)
		}
		for _, base := range bases {
			if relative, err := filepath.Rel(base, name); err == nil && relative != ".." && !strings.HasPrefix(relative, "../") {
				return unreadable(base, filepath.ToSlash(relative), "permission denied")
			}
		}
		return &Condition{Code: "workspace_unreadable", Message: "The image user (UID 1000) cannot read " + name + "; allow other users to read it.", Detected: "permission denied", Next: []string{"chmod", "a+r", name}}
	}
	return &Condition{Code: "compose_invalid", Message: "Compose cannot read the project: " + firstLine(output), Next: []string{"docker", "compose", "--profile", "managed", "config", "--quiet"}}
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return "no output"
}
