package terminal

import "golang.org/x/sys/unix"

const readSettings = unix.TIOCGETA
const writeSettings = unix.TIOCSETA
const flushSettings = unix.TIOCSETAF
