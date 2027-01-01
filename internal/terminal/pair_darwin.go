package terminal

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func terminalName(other *os.File) (string, error) {
	descriptor := int(other.Fd())
	for _, request := range []uint{unix.TIOCPTYGRANT, unix.TIOCPTYUNLK} {
		if err := unix.IoctlSetInt(descriptor, request, 0); err != nil {
			return "", err
		}
	}
	// The system gives a name of up to 128 bytes.
	name := [128]byte{}
	if _, _, code := syscall.Syscall(syscall.SYS_IOCTL, uintptr(descriptor), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&name[0]))); code != 0 {
		return "", code
	}
	text, _, _ := bytes.Cut(name[:], []byte{0})
	return string(text), nil
}

// noCharacter is the value of a key without a function.
const noCharacter = 0xff
