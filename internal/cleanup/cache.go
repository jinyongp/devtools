package cleanup

import "path/filepath"

// Only the configured default cache root is owned here. An absent root never
// means cwd.
func (e Engine) ownedCacheDirectories() []string {
	if !filepath.IsAbs(e.Cache) {
		return nil
	}
	return []string{filepath.Join(e.Cache, "task-queries"), filepath.Join(e.Cache, "collections")}
}
