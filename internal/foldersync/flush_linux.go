package foldersync

import (
	"os"

	"golang.org/x/sys/unix"
)

// flushFolder writes the file system of a folder to the disk. Without it a
// power failure could leave empty files that look like changes of a command.
func flushFolder(folder string) {
	if directory, err := os.Open(folder); err == nil {
		_ = unix.Syncfs(int(directory.Fd()))
		_ = directory.Close()
	}
}
