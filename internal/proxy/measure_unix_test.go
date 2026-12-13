//go:build unix

package proxy

import (
	"net"
	"syscall"
)

// setBacklog listens again on a listening socket, which replaces its backlog.
func setBacklog(listener *net.TCPListener, backlog int) error {
	raw, err := listener.SyscallConn()
	if err != nil {
		return err
	}
	var listenError error
	if err := raw.Control(func(fd uintptr) { listenError = syscall.Listen(int(fd), backlog) }); err != nil {
		return err
	}
	return listenError
}
