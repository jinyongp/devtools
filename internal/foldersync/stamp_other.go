//go:build !linux && !darwin && !windows

package foldersync

import "io/fs"

func StampOf(info fs.FileInfo) Stamp {
	return Stamp{Size: info.Size(), Time: info.ModTime().UnixNano(), Mode: uint16(info.Mode().Perm())}
}
