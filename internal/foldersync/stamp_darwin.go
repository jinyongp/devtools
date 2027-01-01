package foldersync

import (
	"io/fs"
	"syscall"
)

func StampOf(info fs.FileInfo) Stamp {
	s := Stamp{Size: info.Size(), Time: info.ModTime().UnixNano(), Mode: uint16(info.Mode().Perm())}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		s.Change, s.Node = stat.Ctimespec.Nano(), stat.Ino
	}
	return s
}
