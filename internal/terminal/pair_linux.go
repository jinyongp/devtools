package terminal

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

func terminalName(other *os.File) (string, error) {
	descriptor := int(other.Fd())
	number, err := unix.IoctlGetUint32(descriptor, unix.TIOCGPTN)
	if err != nil {
		return "", err
	}
	if err := unix.IoctlSetPointerInt(descriptor, unix.TIOCSPTLCK, 0); err != nil {
		return "", err
	}
	return "/dev/pts/" + strconv.Itoa(int(number)), nil
}

// noCharacter is the value of a key without a function.
const noCharacter = 0
