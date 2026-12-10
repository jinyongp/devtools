package dockermode

import (
	"errors"
	"net"

	"golang.org/x/sys/unix"
)

func peerUID(c *net.UnixConn) (int, error) {
	sys, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Xucred
	var failure error
	if err := sys.Control(func(fd uintptr) { cred, failure = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED) }); err != nil {
		return 0, err
	}
	if failure != nil || cred == nil {
		return 0, errors.Join(errors.New("peer credentials unavailable"), failure)
	}
	return int(cred.Uid), nil
}
