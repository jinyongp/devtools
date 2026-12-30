//go:build !windows

package ports

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/protocol"
)

func (s Store) publishRegistry(ctx context.Context, b []byte) *protocol.Error {
	f, err := os.CreateTemp(s.Directory, ".update-*")
	if err != nil {
		return storageError(err)
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return storageError(err)
	}
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return condition
	}
	if err = os.Rename(f.Name(), filepath.Join(s.Directory, "registry.json")); err != nil {
		return storageError(err)
	}
	d, err := os.Open(s.Directory)
	if err != nil {
		return storageError(err)
	}
	defer d.Close()
	if err = d.Sync(); err != nil {
		return storageError(err)
	}
	return nil
}
