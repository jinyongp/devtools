package remoterun

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Variable is a variable of the shell here.
type Variable struct {
	Name, Value string
	// Paths are the absolute paths in the value that exist here. The variable
	// stays out when one of them is missing there.
	Paths []string
}

// ownVariables belong to the login of each computer.
var ownVariables = []string{
	"HOME", "USER", "LOGNAME", "SHELL", "PATH", "PWD", "OLDPWD", "MAIL", "SHLVL", "_",
	"SSH_CLIENT", "SSH_CONNECTION", "SSH_TTY", "SSH_AUTH_SOCK",
}

// windowsVariables are those that Windows gives to each login. Another system
// can have some of them, too.
var windowsVariables = []string{
	"ALLUSERSPROFILE", "APPDATA", "COMMONPROGRAMFILES", "COMMONPROGRAMFILES(X86)", "COMMONPROGRAMW6432", "COMPUTERNAME", "COMSPEC",
	"HOMEDRIVE", "HOMEPATH", "LOCALAPPDATA", "LOGONSERVER", "NUMBER_OF_PROCESSORS", "OS", "PATHEXT", "PROCESSOR_ARCHITECTURE",
	"PROCESSOR_IDENTIFIER", "PROCESSOR_LEVEL", "PROCESSOR_REVISION", "PROGRAMDATA", "PROGRAMFILES", "PROGRAMFILES(X86)", "PROGRAMW6432",
	"PSMODULEPATH", "PUBLIC", "SESSIONNAME", "SYSTEMDRIVE", "SYSTEMROOT", "TEMP", "TMP", "USERDOMAIN", "USERNAME", "USERPROFILE", "WINDIR",
}

// placeVariables tell devtools about the place where it runs.
var placeVariables = []string{
	"DEVTOOLS_ISOLATED_ROOT", "DEVTOOLS_DOCKER_MODE", "DEVTOOLS_TASK_CONTEXT", "DEVTOOLS_RELEASE_URL",
	"DEVTOOLS_INSTALL_STORAGE_REPORT", programVariable, holdVariable, runVariable,
}

// Variables selects what a command on a host gets from the shell here. Paths
// below the roots move with the project, so they do not have to exist there.
func Variables(environment, roots []string) []Variable {
	list := make([]Variable, 0, len(environment))
	for _, item := range environment {
		name, value, _ := strings.Cut(item, "=")
		if name == "" || slices.Contains(ownVariables, name) || slices.Contains(placeVariables, name) {
			continue
		}
		v := Variable{Name: name, Value: value}
		for _, path := range existingPaths(value) {
			if !slices.ContainsFunc(roots, func(root string) bool { return within(root, path) }) {
				v.Paths = append(v.Paths, path)
			}
		}
		list = append(list, v)
	}
	return list
}

// sameVariable reports whether two names are one variable on this system.
func sameVariable(a, b string) bool {
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}

func within(root, path string) bool {
	return path == root || strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/")
}

// delimiters can surround a path in a value.
const delimiters = ":;,=\"'`()[]{}<>|& \t\r\n"

// existingPaths finds the absolute paths in a value that exist here. A path can
// have spaces and other delimiters in it, so the longest one that exists counts.
func existingPaths(value string) []string {
	found := []string{}
	for start := 0; start < len(value); start++ {
		if !startsPath(value, start) {
			continue
		}
		longest := 0
		for end := start + 1; end <= len(value); end++ {
			if end < len(value) && !strings.ContainsRune(delimiters, rune(value[end])) {
				continue
			}
			path := value[start:end]
			if end > start+1 && !strings.ContainsRune(path, 0) {
				if _, err := os.Lstat(path); err == nil {
					longest = end
				}
			}
			// A name inside a missing directory is missing, too.
			if _, err := os.Lstat(filepath.Dir(path)); err != nil {
				break
			}
		}
		if longest > 0 {
			if path := filepath.Clean(value[start:longest]); path != "/" && !slices.Contains(found, path) {
				found = append(found, path)
			}
			start = longest - 1
		}
	}
	return found
}

// startsPath reports whether an absolute path can start here. The address of a
// website does not.
func startsPath(value string, at int) bool {
	if value[at] != '/' {
		return false
	}
	if before, found := strings.CutSuffix(value[:at], "file://"); found {
		return before == "" || strings.ContainsRune(delimiters, rune(before[len(before)-1]))
	}
	if strings.HasPrefix(value[at:], "//") && at > 0 && value[at-1] == ':' {
		return false
	}
	return at == 0 || strings.ContainsRune(delimiters, rune(value[at-1]))
}

// moved replaces the folder of the project in a value.
func moved(value string, roots []string, there string) string {
	for _, root := range roots {
		if root == "" || root == "/" {
			continue
		}
		result := strings.Builder{}
		rest := value
		for {
			at := strings.Index(rest, root)
			if at < 0 {
				break
			}
			end := at + len(root)
			// Not the middle of another path, or the start of a longer name.
			whole := (at == 0 || !isName(rest[at-1]) || strings.HasSuffix(rest[:at], "file://")) && (end == len(rest) || rest[end] == '/' || !isName(rest[end]))
			result.WriteString(rest[:at])
			if whole {
				result.WriteString(there)
			} else {
				result.WriteString(root)
			}
			rest = rest[end:]
		}
		value = result.String() + rest
	}
	return value
}

func isName(c byte) bool {
	return c == '/' || c == '.' || c == '-' || c == '_' || c >= 0x80 || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// received returns the variables that a command gets there, and the names of
// those that stay out.
func received(list []Variable, roots []string, there string) (environment, left []string) {
	// What follows in a value has slashes, which every system accepts.
	there = filepath.ToSlash(there)
	for _, v := range list {
		if runtime.GOOS == "windows" && slices.ContainsFunc(append(windowsVariables, ownVariables...), func(name string) bool { return sameVariable(name, v.Name) }) {
			continue
		}
		if slices.ContainsFunc(v.Paths, func(path string) bool { _, err := os.Lstat(path); return err != nil }) {
			left = append(left, v.Name)
			continue
		}
		environment = append(environment, v.Name+"="+moved(v.Value, roots, there))
	}
	return environment, left
}
