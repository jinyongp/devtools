//go:build !windows

package proxy

import (
	"errors"
	"syscall"
)

func resetError(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE)
}

func addressUnavailableError(err error) bool { return errors.Is(err, syscall.EADDRNOTAVAIL) }

func timeoutError(err error) bool { return errors.Is(err, syscall.ETIMEDOUT) }
