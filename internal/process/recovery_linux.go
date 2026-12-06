package process

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Linux exposes /proc/stat start times in USER_HZ (100 on supported targets).
const recoveryBirthResolution = 10 * time.Millisecond

func recoveryBoot() (string, error) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	if id := strings.TrimSpace(string(boot)); id != "" {
		return id, nil
	}
	return "", ErrRecoveryUnverified
}

func recoveryNamespace() (string, error) {
	self, err := os.Readlink("/proc/self")
	if err != nil || self != strconv.Itoa(os.Getpid()) {
		return "", ErrRecoveryUnverified
	}
	return os.Readlink("/proc/self/ns/pid")
}

func recoveryBootTime() (time.Time, error) {
	var elapsed unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &elapsed); err != nil {
		return time.Time{}, err
	}
	return time.Now().Add(-time.Duration(elapsed.Nano())), nil
}

func legacyRecoveryBirth(identity string) (string, time.Time, error) {
	boot, start, ok := strings.Cut(identity, ":")
	ticks, err := strconv.ParseUint(start, 10, 63)
	if !ok || len(boot) != 36 || err != nil || ticks > uint64((1<<63-1)/recoveryBirthResolution) {
		return "", time.Time{}, ErrRecoveryUnverified
	}
	origin, err := recoveryBootTime()
	return boot, origin.Add(time.Duration(ticks) * recoveryBirthResolution), err
}

func recoveryMembers(ctx context.Context, session, group int) ([]recoveryMember, error) {
	origin, err := recoveryBootTime()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var members []recoveryMember
	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		member, sid, live, err := linuxRecoveryMember(pid)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			actual, query := unix.Getsid(pid)
			expected := session
			if group != 0 {
				actual, query = unix.Getpgid(pid)
				expected = group
			}
			if query != nil && !errors.Is(query, unix.ESRCH) || query == nil && actual == expected {
				return nil, err
			}
			continue
		}
		if !live || group == 0 && sid != session || group != 0 && member.group != group {
			continue
		}
		if sid != session {
			return nil, ErrRecoveryUnverified
		}
		member.uid, err = linuxRecoveryUID(pid)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		member.born = origin.Add(time.Duration(member.Identity) * recoveryBirthResolution)
		members = append(members, member)
	}
	return members, nil
}

func recoveryIdentity(pid int) (recoveryMember, int, error) {
	member, session, live, err := linuxRecoveryMember(pid)
	if err != nil {
		return recoveryMember{}, 0, err
	}
	if !live {
		return recoveryMember{}, 0, unix.ESRCH
	}
	member.uid, err = linuxRecoveryUID(pid)
	return member, session, err
}

func linuxRecoveryMember(pid int) (recoveryMember, int, bool, error) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return recoveryMember{}, 0, false, err
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return recoveryMember{}, 0, false, ErrRecoveryUnverified
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) <= 19 {
		return recoveryMember{}, 0, false, ErrRecoveryUnverified
	}
	group, groupErr := strconv.Atoi(fields[2])
	sid, sidErr := strconv.Atoi(fields[3])
	ticks, startErr := strconv.ParseUint(fields[19], 10, 63)
	if groupErr != nil || sidErr != nil || startErr != nil || ticks > uint64((1<<63-1)/recoveryBirthResolution) {
		return recoveryMember{}, 0, false, ErrRecoveryUnverified
	}
	return recoveryMember{PID: pid, Identity: ticks, group: group}, sid, fields[0] != "Z" && fields[0] != "X", nil
}

func linuxRecoveryUID(pid int) (int, error) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return -1, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if ids, ok := strings.CutPrefix(line, "Uid:"); ok {
			fields := strings.Fields(ids)
			if len(fields) >= 2 && fields[0] == strconv.Itoa(os.Getuid()) {
				return strconv.Atoi(fields[1])
			}
			return -1, nil
		}
	}
	return -1, ErrRecoveryUnverified
}

func signalRecoveryMember(scope RecoveryScope, member recoveryMember, force bool) (bool, error) {
	// Obtain the kernel handle before re-reading birth and membership. A
	// later PID reuse cannot retarget either signal through this descriptor.
	fd, err := unix.PidfdOpen(member.PID, 0)
	if errors.Is(err, unix.ESRCH) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	current, sid, live, err := linuxRecoveryMember(member.PID)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !live || sid != scope.Session || current.group != scope.Group || current.Identity != member.Identity {
		return false, err
	}
	uid, err := linuxRecoveryUID(member.PID)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || uid != member.uid {
		return false, err
	}
	signal := unix.SIGTERM
	if force {
		signal = unix.SIGKILL
	}
	err = unix.PidfdSendSignal(fd, signal, nil, 0)
	if errors.Is(err, unix.ESRCH) {
		return false, nil
	}
	if err != nil || force {
		return err == nil, err
	}
	err = unix.PidfdSendSignal(fd, unix.SIGCONT, nil, 0)
	if errors.Is(err, unix.ESRCH) {
		err = nil
	}
	return true, err
}
