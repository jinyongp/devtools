package terminal

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func blockSIGTTOU() (func() error, error) {
	var set, old unix.Sigset_t
	index := uint(syscall.SIGTTOU - 1)
	set.Val[index/64] |= 1 << (index % 64)
	if err := unix.PthreadSigmask(unix.SIG_BLOCK, &set, &old); err != nil {
		return nil, err
	}
	return func() error { return unix.PthreadSigmask(unix.SIG_SETMASK, &old, nil) }, nil
}
