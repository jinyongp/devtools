//go:build !windows

package ports

import (
	"errors"
	"syscall"
)

// Refused reports that nothing accepted the connection at the dialed address.
func Refused(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }

func refusedConnection(err error) bool {
	return Refused(err) || errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL)
}
