//go:build !linux && !darwin

package foldersync

import "io/fs"

func stampOf(info fs.FileInfo) stamp {
	return stamp{size: info.Size(), time: info.ModTime().UnixNano(), mode: uint16(info.Mode().Perm())}
}
