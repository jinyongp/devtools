//go:build !windows

package dashboard

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// The detached server cannot report its own failure, so the command that waits
// for it has to recognize a directory that refuses new files.
func TestDashboardNamesARefusedDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires native permission enforcement")
	}
	cache := privateTempDir(t)
	dir := filepath.Join(cache, "dashboard")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkWritable(dir); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("the check left a file", entries, err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if checkWritable(dir) == nil {
		t.Fatal("a directory without write access passed")
	}
	_, e := Manage(context.Background(), "start", cache, privateTempDir(t), "app")
	if e == nil || e.Code != "dashboard_error" || e.Message != "Cannot use the dashboard directory in the devtools cache. Access was denied." {
		t.Fatal(e)
	}
}
