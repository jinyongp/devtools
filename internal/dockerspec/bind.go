package dockerspec

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// ComposeFiles are the names Compose looks for in a project directory.
var ComposeFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml", "compose.override.yaml", "compose.override.yml", "docker-compose.override.yaml", "docker-compose.override.yml"}

// Folder names a bind's host path in records and messages. Compose volume
// keys never start with a dot, so the two do not mix.
func (v Volume) Folder() string {
	if v.Path == "." {
		return "."
	}
	return "./" + v.Path
}

// insideProject reports a clean, relative path that stays in the project.
func insideProject(name string) bool {
	return name != "" && !path.IsAbs(name) && name == path.Clean(name) && name != ".." && !strings.HasPrefix(name, "../")
}

// portable reports a path that names the same file on every host. The rules
// here are checked in a Linux container, but a Windows engine reads `\` as a
// separator and `:` as a stream, and drops trailing dots and spaces.
func portable(name string) bool {
	if strings.ContainsAny(name, `\:`) {
		return false
	}
	return name == "." || !slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool {
		return part != strings.TrimRight(part, ". ")
	})
}

// shortName matches a generated Windows name such as GIT~1.
var shortName = regexp.MustCompile(`^[^/]*~[0-9]`)

// controls reports a path whose contents decide what runs on the host: the
// project's Devtools and Compose files and Git's directory. Hosts may ignore
// case in names.
func controls(name string) bool {
	first, _, _ := strings.Cut(strings.ToLower(name), "/")
	return first == "." || first == "devtools.toml" || first == ".env" || first == ".git" || slices.Contains(ComposeFiles, first) || shortName.MatchString(first)
}

// Below reports whether a project path is strictly inside a directory.
func Below(name, directory string) bool {
	if directory == "." {
		return name != "."
	}
	return strings.HasPrefix(strings.ToLower(name), strings.ToLower(directory)+"/")
}
