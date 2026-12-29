package maintenance

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/jinyongp/devtools/internal/progress"
)

func reportLockWait(ctx context.Context, path string, mode lockMode) func() {
	message := "Waiting for storage access; another operation holds the lock"
	base := strings.TrimSuffix(filepath.Base(path), ".turnstile")
	parent := filepath.Base(filepath.Dir(path))
	if base == "lock" && parent == ".maintenance" {
		message = "Waiting for storage access (maintenance)"
	} else if parent == "tasks" && strings.HasSuffix(base, ".json.lock") {
		message = "Waiting for storage access (profile read)"
		if mode == lockExclusive {
			message = "Waiting for storage access (profile write)"
		}
	} else if base == ".retained-bodies.lock" {
		message = "Waiting for retained data access; another operation holds the lock"
	} else if filepath.Base(filepath.Dir(path)) == ".storage-upgrade" {
		message = "Waiting for another storage upgrade to finish"
	} else if base == "operations.lock" {
		message = "Waiting for another process operation to finish"
	} else if base == "publication.lock" && filepath.Base(filepath.Dir(path)) == "processes" {
		message = "Waiting to register the new execution"
	}
	return progress.Begin(ctx, message)
}
