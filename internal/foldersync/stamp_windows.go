package foldersync

import (
	"io/fs"
	"syscall"
)

// StampOf has the time of creation, because Go does not know the time of the
// last change here.
func StampOf(info fs.FileInfo) Stamp {
	s := Stamp{Size: info.Size(), Time: info.ModTime().UnixNano(), Mode: uint16(info.Mode().Perm())}
	if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		s.Change = data.CreationTime.Nanoseconds()
	}
	return s
}
