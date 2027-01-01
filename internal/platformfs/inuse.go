package platformfs

import "os"

// Rename is os.Rename for files that another program can have open for a moment.
func Rename(from, to string) error {
	return WhileInUse(func() error { return os.Rename(from, to) })
}

// Remove is os.Remove for files that another program can have open for a moment.
func Remove(path string) error { return WhileInUse(func() error { return os.Remove(path) }) }
