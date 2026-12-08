//go:build !windows

package services

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

func validateLeaseIdentity(file *os.File, path string) error {
	if file == nil || !privateRegular(file) {
		return errors.New("invalid inherited lease")
	}
	expected, err := os.Lstat(path)
	if err != nil || !expected.Mode().IsRegular() || expected.Mode().Perm()&0077 != 0 {
		return errors.New("invalid lease path")
	}
	actual, err := file.Stat()
	if err != nil || !os.SameFile(expected, actual) {
		return errors.New("lease identity mismatch")
	}
	return nil
}

func (s Store) readLaunchMarker(id string) (launchMarker, bool, *protocol.Error) {
	var marker launchMarker
	err := tasks.ReadPrivate(s.path(id, "launch.json"), &marker)
	if errors.Is(err, os.ErrNotExist) {
		return marker, false, nil
	}
	if err != nil {
		return marker, false, storageErrorAt("read_launch_marker", err)
	}
	if !validLaunchMarker(marker) {
		return marker, false, corruptStorage("validate_launch_marker")
	}
	return marker, true, nil
}

func (s Store) prepareLaunchUnlocked(ctx context.Context, record Record, snapshots ...*network.ExecutionSnapshot) (*lockedLease, *protocol.Error) {
	if err := tasks.PrivateDir(s.root()); err != nil {
		return nil, storageErrorAt("create_process_root", err)
	}
	staging, err := os.MkdirTemp(s.root(), launchStagingName(record.ID))
	if err != nil {
		return nil, storageErrorAt("create_launch_staging", err)
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(staging)
			_ = syncDirectory(s.root())
		}
	}()

	lease, acquired, err := tryLease(filepath.Join(staging, "lease.lock"), true)
	if err != nil {
		return nil, storageErrorAt("lock_launch_lease", err)
	}
	if !acquired {
		// The staging directory was just created privately, so no other
		// process can hold its lease.
		return nil, invariantStorage("lock_launch_lease")
	}
	keepLease := false
	defer func() {
		if !keepLease {
			_ = lease.unlockClose()
		}
	}()

	if err := writePrivateContext(ctx, filepath.Join(staging, "record.json"), record); err != nil {
		return nil, storageErrorAt("stage_launch_record", err)
	}
	if record.StartedAt == nil && recoverableExecution(record) {
		// Publish the empty scope with the launch record. The native runner
		// replaces it with an unverified intent before starting the app.
		if err := tasks.WritePrivate(filepath.Join(staging, applicationRecovery), recoveryRecord{Execution: record.ID, Complete: true}); err != nil {
			return nil, storageErrorAt("stage_execution_ownership", err)
		}
	}
	if record.ProxyMode {
		if len(snapshots) == 0 || snapshots[0] == nil || snapshots[0].ID != record.NetworkSnapshotID {
			return nil, failure("network_snapshot_required")
		}
		if err := writePrivate(filepath.Join(staging, "network.json"), snapshots[0]); err != nil {
			return nil, storageErrorAt("write_network_snapshot", err)
		}
	}
	if err := writePrivate(filepath.Join(staging, "launch.json"), launchMarker{Version: 1, LeaseHandoff: "inherited-fd"}); err != nil {
		return nil, storageErrorAt("write_launch_marker", err)
	}
	if err := syncDirectory(staging); err != nil {
		return nil, storageErrorAt("sync_launch_staging", err)
	}

	target := filepath.Join(s.root(), record.ID)
	if _, err := os.Lstat(target); err == nil {
		return nil, failure("request_conflict")
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, storageErrorAt("inspect_execution_directory", err)
	}
	if condition := protocol.ContextError(ctx.Err()); condition != nil {
		return nil, condition
	}
	if err := os.Rename(staging, target); err != nil {
		return nil, storageErrorAt("publish_execution_directory", err)
	}
	published = true
	if err := syncDirectory(s.root()); err != nil {
		return nil, storageErrorAt("sync_process_root", err)
	}
	if err := validateLeaseIdentity(lease.file, s.path(record.ID, "lease.lock")); err != nil {
		return nil, storageErrorAt("validate_lease_identity", err)
	}
	keepLease = true
	return lease, nil
}

func platformLaunchMarker() launchMarker {
	return launchMarker{Version: 1, LeaseHandoff: "inherited-fd"}
}
func (s Store) leasePath(id string) string { return s.path(id, "lease.lock") }
