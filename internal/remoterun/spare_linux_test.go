package remoterun

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// onSmallDisk gives the builder a disk with this much room.
func onSmallDisk(t *testing.T, b *builder, room int64) {
	t.Helper()
	program, err := os.Open("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	defer program.Close()
	info, err := program.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("small", b.root(), "tmpfs", 0, "size="+strconv.FormatInt(info.Size()+room, 10)); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = unix.Unmount(b.root(), unix.MNT_DETACH) })
	path := filepath.Join(b.root(), "bin", "build", "devtools")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	copied, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(copied, program); err != nil {
		t.Fatal(err)
	}
	if err := copied.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestFullDisk fills the disk of the host with a command. Its result must still
// get here, and the files must go away there with the next command.
func TestFullDisk(t *testing.T) {
	if os.Getenv("TEST_SMALL_DISK") == "" {
		command := exec.Command("/proc/self/exe", "-test.run=^TestFullDisk$", "-test.v")
		command.Env = append(os.Environ(), "TEST_SMALL_DISK=1")
		command.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
			UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}},
		}
		output, err := command.CombinedOutput()
		if len(output) == 0 || strings.Contains(string(output), "--- SKIP") {
			t.Skipf("needs a file system of its own: %v %s", err, output)
		}
		if err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		return
	}
	b, p := newBuilder(t), folder(t)
	onSmallDisk(t, b, 24<<20)
	shell := func(script string, want int) {
		t.Helper()
		result, output, diagnostic, err := execute(t, b, p, Command{Name: "test", Arguments: []string{"sh", "-c", script}, Environment: os.Environ()}, nil)
		if err != nil || result.Code != want {
			t.Fatalf("%q: %d %v\n%s%s", script, result.Code, err, output, diagnostic)
		}
	}
	const fill = "head -c 99000000 /dev/zero > "
	out := filepath.Join(p.Folder, "out")
	shell(fill+"out; exit 6", 6)
	shell(fill+"out; exit 7", 7)
	if info, err := os.Stat(out); err != nil || info.Size() < spareSize {
		t.Fatalf("%v %v", info, err)
	}
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.Folder, "text"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	shell("cat text && test ! -e out", 0)
	// What is not sent back can only go away with another command.
	shell("mkdir ignored; "+fill+"ignored/out; exit 8", 8)
	shell("rm -r ignored", 0)
	if info, err := os.Stat(filepath.Join(b.root(), "spare")); err != nil || info.Size() != spareSize {
		t.Fatalf("%v %v", info, err)
	}

	// A host that never had much room keeps all of it for the commands.
	b, p = newBuilder(t), folder(t)
	onSmallDisk(t, b, 12<<20)
	shell("head -c 10000000 /dev/zero > out", 0)
}
