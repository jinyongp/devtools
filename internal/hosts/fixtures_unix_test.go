//go:build !windows

package hosts

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"
)

func prepareHostsTestFile(t *testing.T, path string) {}
func assertHostsTestPermissions(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0640 {
		t.Fatal("hosts fixture mode changed", info, err)
	}
}

func TestHostsLockTimeoutIsDistinctFromCanceled(t *testing.T) {
	m, _ := testManager(t)
	file, err := os.OpenFile(m.System.Path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	before, e := m.System.Read()
	if e != nil {
		t.Fatal(e)
	}
	request := Request{Expected: digest(before), Mappings: []Mapping{{"busy.test", "127.0.0.1"}}}
	deadline, stop := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer stop()
	if e := m.System.Apply(deadline, request); e == nil || e.Code != "hosts_busy" {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if e := m.System.Apply(ctx, request); e == nil || e.Code != "canceled" {
		t.Fatal(e)
	}
	if after, e := m.System.Read(); e != nil || digest(after) != digest(before) {
		t.Fatal("the locked file changed", e)
	}
}
