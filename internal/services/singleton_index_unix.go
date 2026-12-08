//go:build !windows

package services

import (
	"context"

	"github.com/jinyongp/devtools/internal/protocol"
)

func (s Store) openIndexInspector(ctx context.Context) (recordInspector, func(), *protocol.Error) {
	return func(id string) (storedExecution, *protocol.Error) {
		return s.inspectLocalRecord(ctx, id, true)
	}, func() {}, nil
}
