package process

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const recoveryBirthResolution = time.Microsecond

// proc_uniqidentifierinfo and PROC_PIDUNIQIDENTIFIERINFO on macOS. The audit
// token signal function validates the PID version inside the kernel.
const procPIDUniqueIdentifierInfo = 17

type darwinProcessIdentity struct {
	Executable     [16]byte
	UniqueID       uint64
	ParentUniqueID uint64
	Version        uint32
	Reserved       uint32
	Reserve        [2]uint64
}

type darwinRecoveryAPI struct {
	pidInfo func(pid, flavor int32, arg uint64, buffer *darwinProcessIdentity, size int32) int32
	signal  func(token *[8]uint32, signal int32) int32
}

var loadDarwinRecoveryAPI = sync.OnceValues(func() (darwinRecoveryAPI, error) {
	var api darwinRecoveryAPI
	for _, symbol := range []struct {
		name     string
		function any
	}{{"proc_pidinfo", &api.pidInfo}, {"proc_signal_with_audittoken", &api.signal}} {
		address, err := purego.Dlsym(purego.RTLD_DEFAULT, symbol.name)
		if err != nil {
			return darwinRecoveryAPI{}, err
		}
		purego.RegisterFunc(symbol.function, address)
	}
	return api, nil
})

func recoveryBoot() (string, error) {
	id, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", ErrRecoveryUnverified
	}
	return id, nil
}

func recoveryNamespace() (string, error) { return "", nil }

func legacyRecoveryBirth(identity string) (string, time.Time, error) {
	seconds, micros, ok := strings.Cut(identity, ":")
	sec, secErr := strconv.ParseInt(seconds, 10, 64)
	usec, usecErr := strconv.ParseInt(micros, 10, 64)
	if !ok || secErr != nil || usecErr != nil || sec <= 0 || usec < 0 || usec >= 1_000_000 {
		return "", time.Time{}, ErrRecoveryUnverified
	}
	return "", time.Unix(sec, usec*1000), nil
}

func recoveryMembers(ctx context.Context, session, group int) ([]recoveryMember, error) {
	var items []unix.KinfoProc
	var err error
	if group != 0 {
		items, err = unix.SysctlKinfoProcSlice("kern.proc.pgrp", group)
	} else {
		items, err = unix.SysctlKinfoProcSlice("kern.proc.all")
	}
	if err != nil {
		return nil, err
	}
	var members []recoveryMember
	for _, item := range items {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		pid := int(item.Proc.P_pid)
		if pid <= 1 || darwinChildState(item.Proc.P_stat) == childExited {
			continue
		}
		sid, err := unix.Getsid(pid)
		if errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if sid != session {
			if group != 0 {
				return nil, ErrRecoveryUnverified
			}
			continue
		}
		member, sid, err := recoveryIdentity(pid)
		if errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if sid == session {
			members = append(members, member)
		}
	}
	return members, nil
}

func recoveryIdentity(pid int) (recoveryMember, int, error) {
	api, err := loadDarwinRecoveryAPI()
	if err != nil {
		return recoveryMember{}, 0, err
	}
	var first, last darwinProcessIdentity
	size := int32(unsafe.Sizeof(first))
	sample := func(out *darwinProcessIdentity) bool {
		return api.pidInfo(int32(pid), procPIDUniqueIdentifierInfo, 0, out, size) == size
	}
	before := sample(&first)
	items, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return recoveryMember{}, 0, err
	}
	if len(items) == 0 || len(items) == 1 && darwinChildState(items[0].Proc.P_stat) == childExited {
		return recoveryMember{}, 0, unix.ESRCH
	}
	sid, err := unix.Getsid(pid)
	if err != nil {
		return recoveryMember{}, 0, err
	}
	if !before || !sample(&last) || first.UniqueID == 0 || first.Version == 0 || first.UniqueID != last.UniqueID || first.Version != last.Version || len(items) != 1 || int(items[0].Proc.P_pid) != pid {
		return recoveryMember{}, 0, ErrRecoveryUnverified
	}
	item := items[0]
	uid := int(item.Eproc.Ucred.Uid)
	if int(item.Eproc.Pcred.P_ruid) != os.Getuid() {
		uid = -1
	}
	started := item.Proc.P_starttime
	return recoveryMember{PID: pid, Identity: first.UniqueID, Version: first.Version, group: int(item.Eproc.Pgid), born: time.Unix(started.Sec, int64(started.Usec)*1000), uid: uid}, sid, nil
}

func signalRecoveryMember(scope RecoveryScope, member recoveryMember, force bool) (bool, error) {
	current, sid, err := recoveryIdentity(member.PID)
	if errors.Is(err, unix.ESRCH) {
		return false, nil
	}
	if err != nil || sid != scope.Session || current.group != scope.Group || current.Identity != member.Identity || current.Version != member.Version || current.uid != member.uid {
		return false, err
	}
	api, err := loadDarwinRecoveryAPI()
	if err != nil {
		return false, err
	}
	token := [8]uint32{5: uint32(member.PID), 7: member.Version}
	signal := unix.SIGTERM
	if force {
		signal = unix.SIGKILL
	}
	if result := api.signal(&token, int32(signal)); result != 0 {
		if syscall.Errno(result) == unix.ESRCH {
			return false, nil
		}
		return false, syscall.Errno(result)
	}
	if !force {
		if result := api.signal(&token, int32(unix.SIGCONT)); result != 0 && syscall.Errno(result) != unix.ESRCH {
			return true, syscall.Errno(result)
		}
	}
	return true, nil
}
