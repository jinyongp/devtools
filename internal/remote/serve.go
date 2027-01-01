package remote

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
)

// Program is devtools on a host.
type Program struct {
	Version, Commit string
	// Serve answers what the sender asks for. It ends with the connection.
	Serve func(ctx context.Context, sender string, connection io.ReadWriter) error
}

// Main runs devtools on the host. The script of this package starts it, or the
// command lines for Windows.
func (p Program) Main(ctx context.Context, arguments []string, in io.Reader, out io.Writer) error {
	build := Build{Version: p.Version, Commit: p.Commit}
	switch {
	case len(arguments) == 2 && arguments[0] == "check":
		if arguments[1] != build.stamp() {
			return errors.New("this is another version of devtools")
		}
		return nil
	case len(arguments) == 2 && arguments[0] == "install":
		if arguments[1] != build.stamp() {
			return errors.New("this is another version of devtools")
		}
		return install()
	case len(arguments) == 3 && arguments[0] == "serve" && senderID.MatchString(arguments[1]):
		// The shell of Windows cannot tell where its own output ends.
		if _, err := io.WriteString(out, "\n"+arguments[2]+"\n"); err != nil {
			return err
		}
		return p.serve(ctx, build, arguments[1], in, out)
	case len(arguments) == 2 && arguments[0] == "serve" && senderID.MatchString(arguments[1]):
		return p.serve(ctx, build, arguments[1], in, out)
	}
	return errors.New("invalid arguments")
}

// install gives an executable on Windows its name.
func install() error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	target := filepath.Join(filepath.Dir(executable), "devtools.exe")
	if err = os.Rename(executable, target); err != nil {
		// Nobody can replace a program that runs, and that one is fine then.
		if _, missing := os.Lstat(target); missing == nil {
			return nil
		}
	}
	return err
}

func (p Program) serve(ctx context.Context, build Build, sender string, in io.Reader, out io.Writer) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	release, err := Hold(ctx, filepath.Dir(executable), sender)
	if err != nil {
		return err
	}
	defer release()
	hello, err := json.Marshal(Hello{Build: build.stamp(), OS: runtime.GOOS, Arch: runtime.GOARCH})
	if err != nil {
		return err
	}
	if _, err := out.Write(append(hello, '\n')); err != nil {
		return err
	}
	tidy(ctx, filepath.Dir(executable), sender)
	return p.Serve(ctx, sender, struct {
		io.Reader
		io.Writer
	}{in, out})
}

// lockOf returns the file that is locked while a build runs. It has a directory
// of its own, because only programs create one that is private on Windows.
func lockOf(directory string) string { return filepath.Join(directory, "use", "lock") }

// Hold keeps a build on the host while it runs and notes who sent it.
func Hold(ctx context.Context, directory, sender string) (func(), error) {
	release, err := maintenance.LockShared(ctx, lockOf(directory))
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(directory, "sender-"+sender), nil, 0600); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// tidy removes the other builds of this sender that nobody uses. A build that
// another computer sent as well stays. Errors only leave files behind.
func tidy(ctx context.Context, own, sender string) {
	builds := filepath.Dir(own)
	entries, err := os.ReadDir(builds)
	if err != nil {
		return
	}
	for _, entry := range entries {
		directory := filepath.Join(builds, entry.Name())
		files, err := os.ReadDir(directory)
		if err != nil {
			continue
		}
		mine, others := false, false
		for _, file := range files {
			if id, sent := strings.CutPrefix(file.Name(), "sender-"); sent {
				mine, others = mine || id == sender, others || id != sender
			}
			if strings.HasPrefix(file.Name(), "new.") {
				// An upload that was cut off without a chance to clean up.
				if info, err := file.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
					_ = os.Remove(filepath.Join(directory, file.Name()))
				}
			}
		}
		if directory == own || !mine {
			continue
		}
		release, free, err := maintenance.TryLockExclusive(ctx, lockOf(directory))
		if err != nil || !free {
			continue
		}
		if others {
			_ = os.Remove(filepath.Join(directory, "sender-"+sender))
			release()
			continue
		}
		// Windows does not remove a program that still runs. The rest then tells
		// the next time whose it was.
		gone := true
		for _, file := range files {
			if !file.IsDir() && !strings.HasPrefix(file.Name(), "sender-") {
				gone = os.Remove(filepath.Join(directory, file.Name())) == nil && gone
			}
		}
		if gone {
			_ = os.RemoveAll(directory)
		}
		release()
		if gone && runtime.GOOS == "windows" {
			// The files of the lock can only go now.
			_ = os.RemoveAll(filepath.Dir(lockOf(directory)))
			_ = os.Remove(directory)
		}
	}
}
