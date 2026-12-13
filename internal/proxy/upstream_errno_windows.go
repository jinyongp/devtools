package proxy

import (
	"errors"

	"golang.org/x/sys/windows"
)

func resetError(err error) bool {
	return errors.Is(err, windows.WSAECONNRESET) || errors.Is(err, windows.WSAECONNABORTED) || errors.Is(err, windows.ERROR_NETNAME_DELETED) || errors.Is(err, windows.ERROR_BROKEN_PIPE)
}

func addressUnavailableError(err error) bool { return errors.Is(err, windows.WSAEADDRNOTAVAIL) }

func timeoutError(err error) bool {
	return errors.Is(err, windows.WSAETIMEDOUT) || errors.Is(err, windows.ERROR_SEM_TIMEOUT)
}
