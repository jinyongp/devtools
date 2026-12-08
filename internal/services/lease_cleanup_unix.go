//go:build !windows

package services

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/storageerr"
)

func (s Store) cleanupLaunchStagingUnlocked() *protocol.Error {
	root := s.root()
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return storageErrorAt("enumerate_launch_staging", err)
	}
	removed := false
	for _, entry := range entries {
		if !validLaunchStagingName(entry.Name()) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		info, statErr := os.Lstat(path)
		if statErr != nil {
			return storageErrorAt("inspect_launch_staging", statErr)
		}
		if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return storageErrorAt("inspect_launch_staging", storageerr.Wrap("check_security", "launch_staging", "public_or_non_directory", platformfs.ErrUnsafe))
		}
		if err := os.RemoveAll(path); err != nil {
			return storageErrorAt("remove_launch_staging", err)
		}
		removed = true
	}
	if removed {
		if err := syncDirectory(root); err != nil {
			return storageErrorAt("sync_process_root", err)
		}
	}
	return nil
}
