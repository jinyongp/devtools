//go:build !windows

package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/gitsync"
	"github.com/jinyongp/devtools/internal/location"
	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/paths"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/remoterun"
	"github.com/jinyongp/devtools/internal/tasks"
)

// remoteFolder is a folder whose commands run on other computers, and what is
// remembered about it here. Below the data directory of devtools are:
//
//	remote/sender             the identity of this computer
//	remote/FOLDER/HOST        the state of the copy on a host
//	remote/kept               files of a host that also changed here
//	remote/silent/HOST        hosts that did not answer
type remoteFolder struct {
	app         *App
	directories paths.Directories
	data        string
	// folder is what goes to the host: the repository around the project, or the
	// project itself. root is the path of the project in it.
	folder, root string
	// repository is set when Git knows the folder.
	repository bool
	exclude    []string
	sender     string
}

const (
	// silentFor is how long a host is not waited for after it did not answer.
	silentFor = 10 * time.Minute
	// unusedPlace is after how long the state of a copy is removed. The host
	// removes the copy, too.
	unusedPlace = 30 * 24 * time.Hour
	placeFile   = "host.json"
)

// placeRecord tells which host a directory of remote/FOLDER is for.
type placeRecord struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

func shortID(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

func (a *App) remoteFolder(ctx context.Context, p project.Context) (*remoteFolder, *protocol.Error) {
	profiles, failure := a.dataDirectory()
	if failure != nil {
		return nil, failure
	}
	f := &remoteFolder{app: a, data: filepath.Join(filepath.Dir(profiles), "remote")}
	var err error
	if f.directories, err = a.currentPaths(); err != nil {
		return nil, directoryError(err)
	}
	project, err := location.Canonical(p.Root)
	if err == nil {
		err = os.MkdirAll(f.data, 0700)
	}
	if err == nil {
		f.sender, err = remote.SenderID(f.data)
	}
	if err != nil {
		return nil, remoteStorageError(err)
	}
	f.folder = project
	if top, found := gitsync.Top(project); found && (top == project || !gitsync.Ignores(ctx, top, project)) {
		f.folder, f.repository = top, true
	}
	f.root = f.inside(project)
	if p.Remote != nil {
		f.exclude = p.Remote.Exclude
	}
	return f, nil
}

func remoteStorageError(err error) *protocol.Error {
	return protocol.WithStorageDetails(protocol.NewError("io_error", "devtools cannot store what it needs to run commands on other computers.", 1, nil), "remote", "write_remote_state", "remote_state", err)
}

// inside returns the path of a directory in the folder.
func (f *remoteFolder) inside(directory string) string {
	relative, err := filepath.Rel(f.folder, directory)
	if err != nil || relative == "." {
		return ""
	}
	return filepath.ToSlash(relative)
}

// below turns paths of devtools.toml into paths in the folder.
func (f *remoteFolder) below(list []string) []string {
	result := make([]string, 0, len(list))
	for _, item := range list {
		result = append(result, path.Join(f.root, project.FolderPath(item)))
	}
	return result
}

// shown turns a path in the folder into one that starts at the project.
func (f *remoteFolder) shown(item string) string {
	relative, err := filepath.Rel(filepath.FromSlash("/"+f.root), filepath.FromSlash("/"+item))
	if err != nil {
		return item
	}
	return relative
}

func (f *remoteFolder) places() string { return filepath.Join(f.data, shortID(f.folder)) }

// check finds out whether the files to send are known.
func (f *remoteFolder) check() error {
	if !f.repository && f.exclude == nil {
		return foldersync.ErrExcludeMissing
	}
	return nil
}

// on returns the folder on one host. It notes the use, which keeps the state.
func (f *remoteFolder) on(place runPlace) (remoterun.Project, error) {
	directory := filepath.Join(f.places(), shortID(place.address))
	p := remoterun.Project{
		Folder: f.folder, Private: directory, Kept: filepath.Join(f.data, "kept"), Host: place.name,
		Exclude: f.exclude, ExcludeRoot: f.root, Index: os.Getenv("GIT_INDEX_FILE"),
	}
	err := os.MkdirAll(directory, 0700)
	if err == nil {
		err = tasks.WritePrivate(filepath.Join(directory, placeFile), placeRecord{Name: place.name, Address: place.address})
	}
	return p, err
}

// client reaches a host.
func (f *remoteFolder) client(place runPlace) *remote.Client {
	return f.app.remoteClient(place, f.data, f.directories.Cache, f.sender)
}

func (a *App) remoteClient(place runPlace, data, cache, sender string) *remote.Client {
	return &remote.Client{
		Name: place.name, Address: place.address, Sockets: remote.SocketDirectory(data), Windows: filepath.Join(data, "windows", shortID(place.address)),
		Build: remote.Build{Version: a.version, Commit: a.commit, Cache: filepath.Join(cache, "remote"), Sender: sender},
	}
}

// awaitedRun is a command whose result did not arrive here.
type awaitedRun struct {
	remoterun.Earlier
	place    runPlace
	attended bool
}

// awaited lists the commands of the folder on all hosts.
func (f *remoteFolder) awaited(ctx context.Context) []awaitedRun {
	list := []awaitedRun{}
	entries, _ := os.ReadDir(f.places())
	for _, entry := range entries {
		directory, record := filepath.Join(f.places(), entry.Name()), placeRecord{}
		if tasks.ReadPrivate(filepath.Join(directory, placeFile), &record) != nil {
			continue
		}
		place := runPlace{name: record.Name, address: record.Address}
		left, attended := remoterun.Project{Folder: f.folder, Private: directory}.Earlier(ctx)
		for _, e := range left {
			list = append(list, awaitedRun{Earlier: e, place: place})
		}
		for _, e := range attended {
			list = append(list, awaitedRun{Earlier: e, place: place, attended: true})
		}
	}
	return list
}

// tidy removes the state of copies that were not used for long. The next use
// starts as on a new host.
func (f *remoteFolder) tidy(ctx context.Context) {
	files, _ := filepath.Glob(filepath.Join(f.data, "*", "*", placeFile))
	unused := func(file string) bool {
		info, err := os.Lstat(file)
		return err == nil && time.Since(info.ModTime()) > unusedPlace
	}
	for _, file := range files {
		directory := filepath.Dir(file)
		if !unused(file) {
			continue
		}
		if left, attended := (remoterun.Project{Private: directory}).Earlier(ctx); len(left)+len(attended) > 0 {
			continue
		}
		release, free, err := maintenance.TryLockExclusive(ctx, filepath.Join(directory, "lock"))
		if err != nil || !free {
			continue
		}
		if unused(file) {
			_ = os.RemoveAll(directory)
			_ = os.Remove(filepath.Dir(directory))
		}
		release()
	}
}

func silentFile(data string, place runPlace) string {
	return filepath.Join(data, "silent", shortID(place.address))
}

// silent reports that a host did not answer a short time ago. Another process
// then finds out whether it is back, which takes as long as the host is off.
func (f *remoteFolder) silent(place runPlace) bool {
	info, err := os.Stat(silentFile(f.data, place))
	if err != nil || time.Since(info.ModTime()) > silentFor {
		return false
	}
	if executable, err := os.Executable(); err == nil {
		command := exec.Command(executable, RemoteProbeCommand, f.data, f.directories.Cache, place.name, place.address)
		command.Env = process.Environment(os.Environ(), map[string]string{"DEVTOOLS_ISOLATED_ROOT": f.directories.IsolatedRoot})
		if process.StartDetached(command) == nil {
			_ = command.Process.Release()
		}
	}
	return true
}

// answered remembers whether a host gave an answer.
func answered(data string, place runPlace, answer bool) {
	file := silentFile(data, place)
	if answer {
		_ = os.Remove(file)
		return
	}
	if os.MkdirAll(filepath.Dir(file), 0700) == nil {
		_ = os.WriteFile(file, nil, 0600)
		now := time.Now()
		_ = os.Chtimes(file, now, now)
	}
}

// RunRemoteProbe connects to a host that did not answer before. Only one process
// does that at a time.
func RunRemoteProbe(ctx context.Context, version, commit string, arguments []string) {
	if len(arguments) != 4 {
		return
	}
	data, place := arguments[0], runPlace{name: arguments[2], address: arguments[3]}
	release, free, err := maintenance.TryLockExclusive(ctx, silentFile(data, place)+".lock")
	if err != nil || !free {
		return
	}
	defer release()
	sender, err := remote.SenderID(data)
	if err != nil {
		return
	}
	session, err := New(version, commit).remoteClient(place, data, arguments[1], sender).Connect(ctx)
	if err == nil {
		session.Close()
	}
	answered(data, place, !noAnswer(err))
}

// noAnswer reports an error of a host that said nothing at all.
func noAnswer(err error) bool {
	unreachable := unreachableError(err)
	return unreachable != nil && unreachable.Silent
}

// sentence makes an error of another program the end of a sentence.
func sentence(err error) string { return strings.TrimRight(strings.TrimSpace(err.Error()), ".") }
