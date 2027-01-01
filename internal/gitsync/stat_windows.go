package gitsync

import (
	"io/fs"
	"syscall"
)

// statOf returns what Git remembers about a file.
func statOf(info fs.FileInfo) fileStat {
	s := fileStat{mtime: uint32(info.ModTime().Unix()), mtimeNanos: uint32(info.ModTime().Nanosecond()), size: uint32(info.Size())}
	if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		created := data.CreationTime.Nanoseconds()
		s.ctime, s.ctimeNanos = uint32(created/1e9), uint32(created%1e9)
	}
	return s
}
