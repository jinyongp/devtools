//go:build !windows

package ports

import (
	"errors"
	"github.com/jinyongp/devtools/internal/protocol"
	"syscall"
)

func BindPermissionDenied(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)
}
func BindAddressInUse(err error) bool { return errors.Is(err, syscall.EADDRINUSE) }
func BindFamilyUnavailable(err error) bool {
	return errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EPROTONOSUPPORT)
}
func availabilityAddressUnavailable(err error) bool {
	return BindFamilyUnavailable(err) || errors.Is(err, syscall.EADDRNOTAVAIL)
}
func availabilityError(error) *protocol.Error { return storageError() }
