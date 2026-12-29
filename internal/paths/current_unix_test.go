//go:build !windows

package paths

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// linkedHome selects a home folder whose path passes through a symlink and
// returns the alias with its physical location.
func linkedHome(t *testing.T) (alias, physical string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	physical, alias = filepath.Join(base, "physical"), filepath.Join(base, "alias")
	if err := os.Mkdir(physical, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("physical", alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", alias)
	for _, key := range []string{"DEVTOOLS_ISOLATED_ROOT", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, "")
	}
	return alias, physical
}

func literalDirectories(t *testing.T, home string) Directories {
	t.Helper()
	dirs, err := Resolve(runtime.GOOS, home, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

func TestCurrentSelectsPhysicalDirectories(t *testing.T) {
	alias, physical := linkedHome(t)
	want := literalDirectories(t, physical)
	// The selection is the same before and after the directories exist.
	for _, stage := range []string{"absent", "present"} {
		if got, err := Current(); err != nil || got != want {
			t.Fatalf("%s: got %+v want %+v: %v", stage, got, want, err)
		}
		if err := os.MkdirAll(literalDirectories(t, alias).Data, 0700); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCurrentFollowsLinkedDataDirectory(t *testing.T) {
	_, physical := linkedHome(t)
	data := literalDirectories(t, physical).Data
	target := filepath.Join(physical, "volume")
	if err := os.MkdirAll(filepath.Dir(data), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, data); err != nil {
		t.Fatal(err)
	}
	if got, err := Current(); err != nil || got.Data != target {
		t.Fatalf("got %+v want data %q: %v", got, target, err)
	}
}

func TestCurrentKeepsSelectionWithoutAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	_, physical := linkedHome(t)
	want := literalDirectories(t, physical)
	if err := os.MkdirAll(want.Data, 0700); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(want.Data)
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0700) })
	if _, err := os.Lstat(want.Data); !os.IsPermission(err) {
		t.Fatalf("data directory is still accessible: %v", err)
	}
	if got, err := Current(); err != nil || got != want {
		t.Fatalf("got %+v want %+v: %v", got, want, err)
	}
}

func TestCurrentKeepsUnresolvableLink(t *testing.T) {
	_, physical := linkedHome(t)
	want := literalDirectories(t, physical)
	data := want.Data
	if err := os.MkdirAll(filepath.Dir(data), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(data), data); err != nil {
		t.Fatal(err)
	}
	if got, err := Current(); err != nil || got.Data != want.Data {
		t.Fatalf("got %+v want data %q: %v", got, want.Data, err)
	}
}
