//go:build !windows

package paths

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

func currentPlatformDirectories() (Directories, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Directories{}, err
	}
	dirs, err := Resolve(runtime.GOOS, home, os.Getenv)
	if err != nil {
		return Directories{}, err
	}
	// Private storage opens every component without following links. Resolve the
	// user's own layout once here, as an isolation root does, so that check keeps
	// refusing links instead of refusing a linked home. Losing access below a
	// link must not select another path: saved cursors stay bound to this one,
	// and the operation that needs the directory reports the cause.
	anyFailure := func(error) bool { return true }
	for _, dir := range []*string{&dirs.Config, &dirs.Data, &dirs.Cache} {
		if *dir, err = physicalPath(*dir, anyFailure); err != nil {
			return Directories{}, err
		}
	}
	return dirs, nil
}

func absoluteIsolatedPath(root string) (string, error) { return filepath.Abs(root) }

// Aliases of one isolation root must not select two daemons.
func canonicalIsolation(abs string) (string, error) { return physicalPath(abs, os.IsNotExist) }

// physicalPath resolves links in the ancestors of abs. Trailing components whose
// failure is accepted by keep stay as written.
func physicalPath(abs string, keep func(error) bool) (string, error) {
	ancestor, suffix := abs, []string{}
	for {
		if resolved, e := filepath.EvalSymlinks(ancestor); e == nil {
			abs = resolved
			for i := len(suffix) - 1; i >= 0; i-- {
				abs = filepath.Join(abs, suffix[i])
			}
			break
		} else if !keep(e) {
			return "", e
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", fmt.Errorf("cannot resolve directory")
		}
		suffix = append(suffix, filepath.Base(ancestor))
		ancestor = parent
	}
	return abs, nil
}
