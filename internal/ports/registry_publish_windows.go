package ports

import (
	"context"

	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/protocol"
)

func (s Store) publishRegistry(ctx context.Context, b []byte) *protocol.Error {
	r, err := platformfs.OpenRoot(s.Directory, false)
	if err != nil {
		return storageError(err)
	}
	defer r.Close()
	if err = r.WriteFile(ctx, "registry.json", b, true); err != nil {
		return storageError(err)
	}
	return nil
}
