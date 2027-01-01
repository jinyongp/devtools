package project

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/location"
	"github.com/jinyongp/devtools/internal/protocol"
)

// Find locates even an invalid configuration so check/fmt can report its source.
func Find(start string) (string, *protocol.Error) {
	dir, err := location.ExistingDirectory(start)
	if err != nil {
		return "", ioError(start, err)
	}
	return locate(dir)
}

// locate returns the nearest configuration in dir or a directory above it. The
// entry itself ends the search, so an unreadable or dangling one is reported
// instead of being replaced by a parent's configuration.
func locate(dir string) (string, *protocol.Error) {
	for {
		path := filepath.Join(dir, Filename)
		if _, err := os.Lstat(path); err == nil {
			return path, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", ioError(path, err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", protocol.NewError("project_not_found", "No devtools.toml was found in this directory or any directory above it. Use --dir or devtools init --profile NAME.", 3, map[string]any{"phase": "resolve", "reason": "not_found"})
		}
		dir = parent
	}
}
