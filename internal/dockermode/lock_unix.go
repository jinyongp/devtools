//go:build !windows

package dockermode

import (
	"errors"
	"os"
	"syscall"
)

// lockSocket takes the exclusive lock that owns a service socket. The kernel
// releases it when the process exits, so a killed service never blocks the
// next one.
func lockSocket(path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrAlreadyServing
		}
		return nil, err
	}
	return func() { _ = file.Close() }, nil
}
