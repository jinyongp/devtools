package gitsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/platformfs"
)

// setup is what makes Git behave the same on the other side. It only goes from
// here to there. Hooks, credentials and programs are not part of it.
type setup struct {
	Format string
	// Config is the text of a configuration file.
	Config string
	// Files belong into the common directory.
	Files []setupFile
	// Hidden are tracked files that remote.exclude leaves out. Git there must not
	// take them for deleted.
	Hidden []string
	// Partial repositories lack objects that Git would download.
	Partial bool
}

type setupFile struct {
	Name string
	Data []byte
}

const (
	excludesName   = "devtools-excludes"
	attributesName = "devtools-attributes"
	shallowName    = "shallow"
)

// sentFiles are sent from the Git directory as they are.
var sentFiles = []string{"info/exclude", "info/attributes", "info/sparse-checkout", shallowName}

// settingsToSend are the settings that change what Git reports about the same
// files, and those of remotes, branches and submodules.
var settingsToSend = map[string][]string{
	"core":        {"autocrlf", "eol", "safecrlf", "whitespace", "quotepath", "checkroundtripencoding", "commentchar", "commentstring", "sparsecheckout", "sparsecheckoutcone"},
	"user":        {"name", "email"},
	"author":      {"name", "email"},
	"committer":   {"name", "email"},
	"status":      {"showuntrackedfiles"},
	"diff":        {"ignoresubmodules"},
	"extensions":  {"partialclone"},
	"remote":      {"pushdefault"},
	"lfs":         {"url", "pushurl"},
	"remote.*":    {"url", "pushurl", "lfsurl", "lfspushurl", "fetch", "push", "tagopt", "prune", "prunetags", "mirror", "promisor", "partialclonefilter"},
	"branch.*":    {"remote", "merge", "rebase", "pushremote", "description"},
	"submodule":   {"recurse", "active"},
	"submodule.*": {"url", "branch", "ignore", "active", "update", "fetchrecursesubmodules", "shallow"},
}

// split returns the section, the part in quotes and the key of a name.
func (s setting) split() (section, sub, key string, quoted bool) {
	first, last := strings.Index(s.Name, "."), strings.LastIndex(s.Name, ".")
	if first < 0 {
		return "", "", s.Name, false
	}
	section, key = s.Name[:first], s.Name[last+1:]
	if first < last {
		return section, s.Name[first+1 : last], key, true
	}
	return section, "", key, false
}

// quoted escapes a text between quotes in a configuration file.
var quoted = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`, "\b", `\b`)

// write adds the setting to the text of a configuration file.
func (s setting) write(text *strings.Builder) {
	section, sub, key, named := s.split()
	if named {
		fmt.Fprintf(text, "[%s \"%s\"]\n", section, strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(sub))
	} else {
		fmt.Fprintf(text, "[%s]\n", section)
	}
	fmt.Fprintf(text, "\t%s = \"%s\"\n", key, quoted.Replace(s.Value))
}

// sent reports whether the other side gets the setting.
func (s setting) sent() bool {
	section, _, key, named := s.split()
	if named {
		section += ".*"
	}
	return slices.Contains(settingsToSend[section], key) && !(section == "submodule.*" && key == "update" && strings.HasPrefix(s.Value, "!"))
}

// local returns the settings of the repository itself.
func (r *repository) local(ctx context.Context) ([]setting, error) {
	output, err := r.run(ctx, nil, "config", "--local", "--list", "-z")
	return parseSettings(output), err
}

func (r *repository) config() string {
	text := &strings.Builder{}
	last := map[string]int{}
	for at, item := range r.settings {
		last[item.Name] = at
	}
	// The defaults keep settings of the other side's user out.
	for _, item := range []setting{{"core.autocrlf", "false"}, {"core.eol", "native"}, {"core.quotepath", "true"}, {"status.showuntrackedfiles", "normal"}} {
		if _, known := last[item.Name]; !known {
			item.write(text)
		}
	}
	for at, item := range r.settings {
		if !item.sent() {
			continue
		}
		// Only these can have several values. Otherwise the last one counts.
		if section, _, _, named := item.split(); !(named && (section == "remote" || section == "branch")) && item.Name != "submodule.active" && last[item.Name] != at {
			continue
		}
		item.Value = withoutLogin(item.Value)
		item.write(text)
	}
	// What this file system cannot do is not expected from the other one either.
	for _, name := range []string{"core.filemode", "core.symlinks"} {
		if value := r.setting(name); value != "" && !r.enabled(name) {
			setting{name, "false"}.write(text)
		}
	}
	if r.enabled("core.ignorecase") {
		setting{"core.ignorecase", "true"}.write(text)
	}
	abbreviation := strings.ToLower(r.setting("core.abbrev"))
	if abbreviation == "" || abbreviation == "auto" {
		abbreviation = fmt.Sprint(r.shortest())
	}
	setting{"core.abbrev", abbreviation}.write(text)
	return text.String()
}

var login = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://[^/?#]*@`)

// withoutLogin removes a password from the address of a remote. In web
// addresses the name can also be a token.
func withoutLogin(value string) string {
	prefix := login.FindString(value)
	if prefix == "" {
		return value
	}
	scheme, user, _ := strings.Cut(strings.TrimSuffix(prefix, "@"), "://")
	rest := value[len(prefix):]
	name, _, _ := strings.Cut(user, ":")
	if lower := strings.ToLower(scheme); lower == "ssh" || strings.HasSuffix(lower, "+ssh") {
		if plain, err := url.PathUnescape(name); err == nil && !strings.Contains(plain, ":") {
			return scheme + "://" + name + "@" + rest
		}
	}
	return scheme + "://" + rest
}

// userFile reads a file that a setting names, or its default in the user's
// configuration directory.
func (r *repository) userFile(ctx context.Context, name, standard string) ([]byte, error) {
	path := r.setting(name)
	home, _ := os.UserHomeDir()
	switch {
	case path == "" && slices.ContainsFunc(r.settings, func(s setting) bool { return s.Name == name }):
		return nil, nil
	case path == "":
		directory := os.Getenv("XDG_CONFIG_HOME")
		if directory == "" {
			if home == "" {
				return nil, nil
			}
			directory = filepath.Join(home, ".config")
		}
		path = filepath.Join(directory, "git", standard)
	case strings.HasPrefix(path, "~/"):
		path = filepath.Join(home, path[2:])
	case path[0] == '~' || strings.HasPrefix(path, "%(prefix)"):
		output, err := r.run(ctx, nil, "config", "--type=path", "--get", name)
		if err != nil {
			return nil, err
		}
		path = strings.TrimSuffix(string(output), "\n")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.folder, path)
	}
	// Git ignores a name that it cannot read as a file, too.
	data, _ := os.ReadFile(path)
	return data, nil
}

// setup collects what to send and the ignore patterns outside the folder.
func (r *repository) setup(ctx context.Context) (setup, foldersync.Repository, error) {
	s := setup{Format: r.format, Partial: r.setting("extensions.partialclone") != ""}
	for _, item := range r.settings {
		if strings.HasPrefix(item.Name, "remote.") && strings.HasSuffix(item.Name, ".promisor") && item.Value == "true" {
			s.Partial = true
		}
	}
	patterns := foldersync.Repository{IgnoreCase: r.enabled("core.ignorecase")}
	if r.git == nil {
		patterns.IgnoreCase = runtime.GOOS == "darwin" || runtime.GOOS == "windows"
	}
	for _, item := range []struct{ name, setting, standard string }{{excludesName, "core.excludesfile", "ignore"}, {attributesName, "core.attributesfile", "attributes"}} {
		data, err := r.userFile(ctx, item.setting, item.standard)
		if err != nil {
			return s, patterns, err
		}
		s.Files = append(s.Files, setupFile{item.name, data})
	}
	for _, name := range sentFiles {
		directory := r.common
		if name == "info/sparse-checkout" {
			directory = r.directory
		}
		data, err := readFile(filepath.Join(directory, filepath.FromSlash(name)))
		if err != nil {
			return s, patterns, err
		}
		s.Files = append(s.Files, setupFile{name, data})
	}
	patterns.Patterns = slices.Concat(bytes.TrimSuffix(s.file(excludesName), []byte("\n")), []byte("\n"), s.file("info/exclude"))
	if r.git != nil {
		s.Config = r.config()
	}
	return s, patterns, nil
}

func (s setup) file(name string) []byte {
	for _, item := range s.Files {
		if item.Name == name {
			return item.Data
		}
	}
	return nil
}

func (s setup) set(name string, data []byte) {
	for at := range s.Files {
		if s.Files[at].Name == name {
			s.Files[at].Data = data
		}
	}
}

func (s setup) name() string {
	digest := sha256.New()
	// The fields have a fixed order.
	_ = gob.NewEncoder(digest).Encode(s)
	return hex.EncodeToString(digest.Sum(nil))
}

// write makes the settings of a copied repository equal to the sent ones.
// Nothing else keeps settings there, so the file is replaced as a whole.
func (s setup) write(r *repository, initial, worktree string) error {
	text := &strings.Builder{}
	text.WriteString(initial)
	text.WriteString(s.Config)
	fmt.Fprintf(text, "[core]\n\tbare = false\n\texcludesfile = \"%s\"\n\tattributesfile = \"%s\"\n",
		quoted.Replace(filepath.ToSlash(filepath.Join(r.common, excludesName))), quoted.Replace(filepath.ToSlash(filepath.Join(r.common, attributesName))))
	fmt.Fprintf(text, "[lfs]\n\tstorage = %s\n[core]\n", largeDirectory)
	if worktree != "" {
		fmt.Fprintf(text, "\tworktree = \"%s\"\n", quoted.Replace(worktree))
	}
	if s.Partial {
		text.WriteString("\trepositoryformatversion = 1\n")
	}
	files := map[string][]byte{"config": []byte(text.String())}
	for _, item := range s.Files {
		if !filepath.IsLocal(filepath.FromSlash(item.Name)) {
			return fmt.Errorf("the name %q is invalid", item.Name)
		}
		files[item.Name] = item.Data
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		path := filepath.Join(r.common, filepath.FromSlash(name))
		if err := r.replace(path, files[name]); err != nil {
			return err
		}
	}
	return nil
}

// replaceFile writes a file unless it already has the content. Without content
// it must not exist. The temporary file is next to it.
func replaceFile(path string, data []byte) error {
	return replaceBy(filepath.Join(filepath.Dir(path), foldersync.TemporaryName()), path, data)
}

func replaceBy(temporary, path string, data []byte) error {
	old, err := readFile(path)
	if err != nil || old != nil && data != nil && bytes.Equal(old, data) || old == nil && data == nil {
		return err
	}
	if data == nil {
		return platformfs.Remove(path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0777); err != nil {
		return err
	}
	file, err := newFile(temporary)
	if err != nil {
		return err
	}
	defer os.Remove(temporary)
	_, err = file.Write(data)
	if err = firstError(err, file.Close()); err != nil {
		return err
	}
	return platformfs.Rename(temporary, path)
}

// newFile creates a file with the usual permissions. An earlier process can have
// left one that is not complete.
func newFile(path string) (*os.File, error) {
	if err := platformfs.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
}

// temporary is the name for a file of the repository that is not complete. Only
// the holder of the owner's lock uses it, for one file at a time, so that nothing
// stays behind after the next change. It is not next to the target, as Git takes
// unknown files for broken references and for parts of an unfinished operation.
func (r *repository) temporary() string {
	return filepath.Join(r.common, ".devtools-"+r.tag())
}

// tag is a name for the owner.
func (r *repository) tag() string {
	digest := sha256.Sum256([]byte(r.owner))
	return hex.EncodeToString(digest[:8])
}

// replace does the same as replaceFile for a file of the repository.
func (r *repository) replace(path string, data []byte) error {
	if replaceBy(r.temporary(), path, data) == nil {
		return nil
	}
	// A directory of the repository can be a link to another file system.
	return replaceFile(path, data)
}

func firstError(list ...error) error {
	for _, err := range list {
		if err != nil {
			return err
		}
	}
	return nil
}
