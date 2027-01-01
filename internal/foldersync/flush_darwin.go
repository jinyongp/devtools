package foldersync

import "golang.org/x/sys/unix"

// flushFolder writes the file systems to the disk. Without it a power failure
// could leave empty files that look like changes of a command.
func flushFolder(string) { _ = unix.Sync() }
