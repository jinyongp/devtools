package maintenance

import (
	"context"
	"github.com/jinyongp/devtools/internal/platformfs"
	"path/filepath"
)

func Write(path string, data []byte) error {
	return WriteContext(context.Background(), path, data)
}

func WriteContext(ctx context.Context, path string, data []byte) error {
	root, err := platformfs.OpenRoot(filepath.Dir(path), true)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.WriteFile(ctx, filepath.Base(path), data, true)
}
