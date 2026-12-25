//go:build linux

package dockerlaunch

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// Main runs the launcher: it returns only when it does not start the
// command, with the launcher exit code.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintln(stderr, Failed+err.Error())
		return ExitCode
	}
	options, err := ParseArgs(args)
	if err != nil {
		return fail(err)
	}
	payload, err := Read(stdin)
	if err != nil {
		return fail(err)
	}
	passwd, _ := os.ReadFile("/etc/passwd")
	group, _ := os.ReadFile("/etc/group")
	account, err := Resolve(options.User, passwd, group)
	if err != nil {
		return fail(err)
	}
	for i := range payload.Files {
		if payload.Files[i].UID == Inherit {
			payload.Files[i].UID = account.UID
		}
		if payload.Files[i].GID == Inherit {
			payload.Files[i].GID = account.GID
		}
		err := write(payload.Files[i])
		clear(payload.Files[i].Content)
		if err != nil {
			return fail(err)
		}
	}
	env := Environ(os.Environ(), payload.Env, account.Home, options.KeepHome)
	program, err := lookPath(options.Argv[0], env)
	if err != nil {
		return fail(err)
	}
	if _, err := fmt.Fprintln(stdout, Ready); err != nil {
		return fail(err)
	}
	if len(options.DropCaps) > 0 {
		// The bounding set belongs to a thread, and the command takes the
		// one of the thread that starts it. Without them there, not even a
		// command that runs as root gets the capabilities.
		runtime.LockOSThread()
		for _, name := range options.DropCaps {
			if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_CAPBSET_DROP, capabilities[name], 0); errno != 0 {
				return fail(fmt.Errorf("cannot give up capability %s: %w", name, errno))
			}
		}
	}
	if os.Getuid() == 0 && (account.UID != 0 || account.GID != 0) {
		own(account.UID)
		if err := syscall.Setgroups(account.Groups); err != nil {
			return fail(fmt.Errorf("cannot set groups: %w", err))
		}
		if err := syscall.Setgid(account.GID); err != nil {
			return fail(fmt.Errorf("cannot switch to group %d: %w", account.GID, err))
		}
		if err := syscall.Setuid(account.UID); err != nil {
			return fail(fmt.Errorf("cannot switch to user %d: %w", account.UID, err))
		}
	}
	err = syscall.Exec(program, options.Argv, env)
	return fail(fmt.Errorf("cannot start %s: %w", options.Argv[0], err))
}

// own gives the container's output pipes to the user the command runs as, as
// the engine does for a container it starts as that user: a program that
// opens /dev/stdout or /dev/stderr again could not otherwise. A stream that
// cannot change its owner keeps it, and the command still starts.
func own(uid int) {
	for fd := 0; fd <= 2; fd++ {
		var stat syscall.Stat_t
		if syscall.Fstat(fd, &stat) != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFIFO {
			continue // such as /dev/null, which every process shares
		}
		_ = syscall.Fchown(fd, uid, -1)
	}
}

// write creates one secret file with its owner and mode, and checks what
// landed on disk.
func write(f File) error {
	if info, err := os.Lstat(filepath.Dir(f.Target)); err != nil || !info.IsDir() {
		return fmt.Errorf("the directory of secret file %s is missing", f.Target)
	}
	file, err := os.OpenFile(f.Target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("cannot create secret file %s: %w", f.Target, err)
	}
	_, err = file.Write(f.Content)
	// The mode comes first: changing a file someone else owns takes a
	// capability the service may have given up.
	if err == nil {
		err = file.Chmod(os.FileMode(f.Mode))
	}
	if err == nil {
		err = file.Chown(f.UID, f.GID)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("cannot write secret file %s: %w", f.Target, err)
	}
	info, err := os.Lstat(f.Target)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Size() != int64(len(f.Content)) || uint32(info.Mode().Perm()) != f.Mode || !ok || int(stat.Uid) != f.UID || int(stat.Gid) != f.GID {
		return fmt.Errorf("secret file %s does not match what was written", f.Target)
	}
	return nil
}

// lookPath finds the command with the PATH of the environment it runs in.
func lookPath(name string, env []string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	path := ""
	for _, pair := range env {
		if value, ok := strings.CutPrefix(pair, "PATH="); ok {
			path = value
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s: %w", name, exec.ErrNotFound)
}
