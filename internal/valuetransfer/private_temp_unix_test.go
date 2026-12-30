//go:build !windows

package valuetransfer

import (
	"testing"

	"github.com/jinyongp/devtools/internal/testfs"
)

func privateTempDir(t *testing.T) string { return testfs.TempDir(t) }
