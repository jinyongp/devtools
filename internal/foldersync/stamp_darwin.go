package foldersync

import (
	"io/fs"
	"syscall"
)

func stampOf(info fs.FileInfo) stamp {
	s := stamp{size: info.Size(), time: info.ModTime().UnixNano(), mode: uint16(info.Mode().Perm())}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		s.change, s.node = stat.Ctimespec.Nano(), stat.Ino
	}
	return s
}
