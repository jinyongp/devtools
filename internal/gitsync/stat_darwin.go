package gitsync

import (
	"io/fs"
	"syscall"
)

// statOf returns what Git remembers about a file.
func statOf(info fs.FileInfo) fileStat {
	s := fileStat{mtime: uint32(info.ModTime().Unix()), mtimeNanos: uint32(info.ModTime().Nanosecond()), size: uint32(info.Size())}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		s.ctime, s.ctimeNanos = uint32(stat.Ctimespec.Sec), uint32(stat.Ctimespec.Nsec)
		s.device, s.node, s.user, s.group = uint32(stat.Dev), uint32(stat.Ino), stat.Uid, stat.Gid
	}
	return s
}
