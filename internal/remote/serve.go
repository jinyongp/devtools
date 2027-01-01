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

// Main runs devtools on the host. The script of this package starts it.
func Main(ctx context.Context, arguments []string, version, commit string, in io.Reader, out io.Writer) error {
	build := Build{Version: version, Commit: commit}
	switch {
	case len(arguments) == 2 && arguments[0] == "check":
		if arguments[1] != build.stamp() {
			return errors.New("this is another version of devtools")
		}
		return nil
	case len(arguments) == 2 && arguments[0] == "serve" && senderID.MatchString(arguments[1]):
		return serve(ctx, build, arguments[1], in, out)
	}
	return errors.New("invalid arguments")
}

func serve(ctx context.Context, build Build, sender string, in io.Reader, out io.Writer) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	release, err := hold(ctx, filepath.Dir(executable), sender)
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
	_, err = io.Copy(io.Discard, in)
	return err
}

// hold keeps a build on the host while it runs and notes who sent it.
func hold(ctx context.Context, directory, sender string) (func(), error) {
	release, err := maintenance.LockShared(ctx, filepath.Join(directory, "lock"))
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
		release, free, err := maintenance.TryLockExclusive(ctx, filepath.Join(directory, "lock"))
		if err != nil || !free {
			continue
		}
		if others {
			_ = os.Remove(filepath.Join(directory, "sender-"+sender))
		} else {
			_ = os.RemoveAll(directory)
		}
		release()
	}
}
