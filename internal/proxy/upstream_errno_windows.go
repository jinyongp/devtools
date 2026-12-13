package proxy

import (
	"errors"
	"net"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// Windows retries a refused connect for about two seconds before reporting it,
// which would use up the whole retry budget on one attempt. A listening
// loopback port answers much sooner.
const refusalWait = 250 * time.Millisecond

func errUnansweredDial(network string) error {
	return &net.OpError{Op: "dial", Net: network, Err: os.NewSyscallError("connectex", windows.WSAECONNREFUSED)}
}

func resetError(err error) bool {
	return errors.Is(err, windows.WSAECONNRESET) || errors.Is(err, windows.WSAECONNABORTED) || errors.Is(err, windows.ERROR_NETNAME_DELETED) || errors.Is(err, windows.ERROR_BROKEN_PIPE)
}

func addressUnavailableError(err error) bool { return errors.Is(err, windows.WSAEADDRNOTAVAIL) }

func timeoutError(err error) bool {
	return errors.Is(err, windows.WSAETIMEDOUT) || errors.Is(err, windows.ERROR_SEM_TIMEOUT)
}
