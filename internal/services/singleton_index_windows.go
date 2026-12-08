package services

import (
	"context"
	"errors"
	"os"

	"github.com/jinyongp/devtools/internal/platformfs"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

func (s Store) openIndexInspector(_ context.Context) (recordInspector, func(), *protocol.Error) {
	root, err := platformfs.OpenRoot(s.root(), false)
	if err != nil {
		return nil, nil, storageErrorAt("open_execution_index_directory", err)
	}
	return func(id string) (storedExecution, *protocol.Error) {
		child, err := root.OpenChildDirectory(id)
		if errors.Is(err, os.ErrNotExist) {
			return storedExecution{State: executionMissing}, nil
		}
		if err != nil {
			return storedExecution{}, storageErrorAt("inspect_execution_directory", err)
		}
		defer child.Close()
		read := func(name string, v any) error {
			file, err := child.OpenChildRead(name)
			if err != nil {
				return err
			}
			defer file.Close()
			return tasks.DecodeDocument(file, v)
		}
		disk, err := readDiskRecordFrom(s.path(id, "record.json"), func(v any) error { return read("record.json", v) })
		record := disk.Metadata
		record.DetailRetired = disk.RetiredAt != nil
		return classifyStoredExecution(id, record, err, func() (archiveMarker, bool, *protocol.Error) {
			return readExecutionMarker(func(v any) error { return read("record.archive.json", v) })
		})
	}, func() { _ = root.Close() }, nil
}
