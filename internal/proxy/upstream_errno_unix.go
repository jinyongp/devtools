//go:build !windows

package proxy

import (
	"errors"
	"net"
	"os"
	"syscall"
	"time"
)

// A closed loopback port refuses at once, so dials keep their own timeout.
const refusalWait time.Duration = 0

func errUnansweredDial(network string) error {
	return &net.OpError{Op: "dial", Net: network, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
}

func resetError(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE)
}

func addressUnavailableError(err error) bool { return errors.Is(err, syscall.EADDRNOTAVAIL) }

func timeoutError(err error) bool { return errors.Is(err, syscall.ETIMEDOUT) }
