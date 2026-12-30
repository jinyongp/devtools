package terminal

import "golang.org/x/sys/unix"

const readSettings = unix.TCGETS
const writeSettings = unix.TCSETS
const flushSettings = unix.TCSETSF
