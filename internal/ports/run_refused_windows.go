package ports

import (
	"errors"
	"golang.org/x/sys/windows"
)

// Refused reports that nothing accepted the connection at the dialed address.
func Refused(err error) bool { return errors.Is(err, windows.WSAECONNREFUSED) }

func refusedConnection(err error) bool {
	return Refused(err) || errors.Is(err, windows.WSAEAFNOSUPPORT) || errors.Is(err, windows.WSAEADDRNOTAVAIL)
}
