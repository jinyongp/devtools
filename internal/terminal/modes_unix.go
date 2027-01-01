//go:build linux || darwin

package terminal

import (
	"os"

	"golang.org/x/sys/unix"
)

// unusedCharacter stands for a key that has no function.
const unusedCharacter = 255

var characters = map[uint8]int{
	1: unix.VINTR, 2: unix.VQUIT, 3: unix.VERASE, 4: unix.VKILL, 5: unix.VEOF, 6: unix.VEOL, 7: unix.VEOL2,
	8: unix.VSTART, 9: unix.VSTOP, 10: unix.VSUSP, 12: unix.VREPRINT, 13: unix.VWERASE, 14: unix.VLNEXT, 18: unix.VDISCARD,
}

var inputFlags = map[uint8]uint32{
	30: unix.IGNPAR, 31: unix.PARMRK, 32: unix.INPCK, 33: unix.ISTRIP, 34: unix.INLCR, 35: unix.IGNCR, 36: unix.ICRNL,
	38: unix.IXON, 39: unix.IXANY, 40: unix.IXOFF, 41: unix.IMAXBEL, 42: unix.IUTF8,
}

var lineFlags = map[uint8]uint32{
	50: unix.ISIG, 51: unix.ICANON, 53: unix.ECHO, 54: unix.ECHOE, 55: unix.ECHOK, 56: unix.ECHONL, 57: unix.NOFLSH,
	58: unix.TOSTOP, 59: unix.IEXTEN, 60: unix.ECHOCTL, 61: unix.ECHOKE,
}

var outputFlags = map[uint8]uint32{ProcessOutput: unix.OPOST, 72: unix.ONLCR, 73: unix.OCRNL, 74: unix.ONOCR, 75: unix.ONLRET}

// Modes reads the settings of a terminal.
func Modes(file *os.File) ([]Mode, error) {
	settings, err := unix.IoctlGetTermios(int(file.Fd()), readSettings)
	if err != nil {
		return nil, err
	}
	list := []Mode{}
	for number, at := range characters {
		value := uint32(settings.Cc[at])
		if value == noCharacter {
			value = unusedCharacter
		}
		list = append(list, Mode{number, value})
	}
	add := func(flags map[uint8]uint32, set uint32) {
		for number, flag := range flags {
			value := uint32(0)
			if set&flag != 0 {
				value = 1
			}
			list = append(list, Mode{number, value})
		}
	}
	add(inputFlags, uint32(settings.Iflag))
	add(lineFlags, uint32(settings.Lflag))
	add(outputFlags, uint32(settings.Oflag))
	return list, nil
}

// SetModes changes the settings of a terminal that the list has.
func SetModes(file *os.File, list []Mode) error {
	settings, err := unix.IoctlGetTermios(int(file.Fd()), readSettings)
	if err != nil {
		return err
	}
	for _, mode := range list {
		if at, known := characters[mode.Number]; known {
			settings.Cc[at] = uint8(mode.Value)
			if mode.Value == unusedCharacter {
				settings.Cc[at] = noCharacter
			}
		}
		if flag, known := inputFlags[mode.Number]; known {
			setFlag(&settings.Iflag, flag, mode.Value != 0)
		}
		if flag, known := lineFlags[mode.Number]; known {
			setFlag(&settings.Lflag, flag, mode.Value != 0)
		}
		if flag, known := outputFlags[mode.Number]; known {
			setFlag(&settings.Oflag, flag, mode.Value != 0)
		}
	}
	return unix.IoctlSetTermios(int(file.Fd()), writeSettings, settings)
}

func setFlag[T uint32 | uint64](flags *T, flag uint32, on bool) {
	if *flags &^= T(flag); on {
		*flags |= T(flag)
	}
}

// HideInput stops showing what is typed. Typed input stays for the next reader.
// The returned function restores the terminal.
func HideInput(file *os.File) (func(), error) {
	return changed(file, func(settings *unix.Termios) { setFlag(&settings.Lflag, unix.ECHO, false) })
}

// PassThrough hands every key to the program that reads the terminal, and with
// output every character that programs write to the screen. The returned
// function restores the terminal. Typed input stays for the next reader.
func PassThrough(file *os.File, output bool) (func(), error) {
	return changed(file, func(settings *unix.Termios) {
		setFlag(&settings.Iflag, unix.IGNBRK|unix.BRKINT|unix.PARMRK|unix.ISTRIP|unix.INLCR|unix.IGNCR|unix.ICRNL|unix.IXON, false)
		setFlag(&settings.Lflag, unix.ECHO|unix.ECHONL|unix.ICANON|unix.ISIG|unix.IEXTEN, false)
		setFlag(&settings.Cflag, unix.CSIZE|unix.PARENB, false)
		setFlag(&settings.Cflag, unix.CS8, true)
		if output {
			setFlag(&settings.Oflag, unix.OPOST, false)
		}
		settings.Cc[unix.VMIN], settings.Cc[unix.VTIME] = 1, 0
	})
}

func changed(file *os.File, update func(*unix.Termios)) (func(), error) {
	descriptor := int(file.Fd())
	previous, err := unix.IoctlGetTermios(descriptor, readSettings)
	if err != nil {
		return nil, err
	}
	next := *previous
	update(&next)
	change := func(settings *unix.Termios) error {
		return WithSIGTTOUBlocked(func() error { return unix.IoctlSetTermios(descriptor, writeSettings, settings) })
	}
	if err := change(&next); err != nil {
		return nil, err
	}
	return func() { _ = change(previous) }, nil
}
