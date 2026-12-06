package ports

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
)

// RunOwner identifies the controller holding a service claim, never the app PID.
// It is ephemeral lock metadata, excluded from registry and backup documents.
type RunOwner struct {
	Kind        string `json:"kind"`
	Command     string `json:"command"`
	ExecutionID string `json:"execution_id,omitempty"`
}

type runMetadata struct {
	Version    int    `json:"version"`
	Generation string `json:"generation"`
	PID        int    `json:"pid"`
	Identity   string `json:"identity"`
	RunOwner
}

// DetachedOwner is the launch identity left by a managed service claim. It is
// evidence for a platform recovery check, not permission to signal a PID.
type DetachedOwner struct {
	PID      int
	Identity string
}

func (s Store) ReadDetachedOwner(ctx context.Context, instance string, expected RunOwner) (DetachedOwner, *protocol.Error) {
	if decoded, err := hex.DecodeString(instance); err != nil || len(decoded) != 16 {
		return DetachedOwner{}, nil
	}
	entries, err := os.ReadDir(s.Directory)
	if errors.Is(err, os.ErrNotExist) {
		return DetachedOwner{}, nil
	}
	if err != nil {
		return DetachedOwner{}, storageError(err)
	}
	prefix := "run-" + instance + "-"
	var owner DetachedOwner
	for _, entry := range entries {
		if ctx.Err() != nil {
			return DetachedOwner{}, protocol.ContextError(ctx.Err())
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".lock") {
			continue
		}
		file, failure := s.lock(ctx, name, false, false)
		if failure != nil {
			if failure.Code == "port_run_active" {
				continue
			}
			return DetachedOwner{}, failure
		}
		if file == nil {
			continue
		}
		var m runMetadata
		if f, ok := file.(metadataFile); ok {
			if data, err := readRunOwner(f); err == nil {
				if json.Unmarshal(data, &m) != nil {
					m = runMetadata{}
				}
			}
		}
		_ = file.Close()
		if m.RunOwner != expected || m.Kind != "managed" || m.Version != 1 || m.PID <= 1 || m.Identity == "" {
			continue
		}
		if generation, err := hex.DecodeString(m.Generation); err != nil || len(generation) != 16 {
			continue
		}
		observed := DetachedOwner{PID: m.PID, Identity: m.Identity}
		if owner.PID != 0 && owner != observed {
			return DetachedOwner{}, nil
		}
		owner = observed
	}
	return owner, nil
}

type metadataFile interface {
	io.ReadWriteSeeker
	Truncate(int64) error
}

func readRunOwner(f metadataFile) ([]byte, error) {
	if _, err := f.Seek(1, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if len(data) > 4096 && err == nil {
		return nil, errors.New("run owner record exceeds its limit")
	}
	return data, err
}

// Byte zero is reserved for the Windows lock. Metadata starts after that byte
// so another controller can read it without bypassing the exclusive lease.
func publishRunOwner(lease io.Closer, owner RunOwner) {
	f, ok := lease.(metadataFile)
	if !ok {
		return
	}
	if f.Truncate(1) != nil {
		return
	}
	identity, err := runProcessIdentity(os.Getpid())
	if err != nil {
		return
	}
	generation := make([]byte, 16)
	if _, err = rand.Read(generation); err != nil {
		return
	}
	if owner.Kind == "" {
		owner.Kind = "foreground"
	}
	metadata := runMetadata{Version: 1, Generation: hex.EncodeToString(generation), PID: os.Getpid(), Identity: identity, RunOwner: owner}
	data, err := json.Marshal(metadata)
	if err != nil {
		return
	}
	if _, err = f.Seek(1, io.SeekStart); err == nil {
		_, _ = f.Write(data)
	}
}

func unavailableOwner(reason string) map[string]any {
	return map[string]any{"status": "unavailable", "kind": nil, "pid": nil, "execution_id": nil, "command": nil, "reason": reason}
}

func failedOwnerObservation(reason string, cause error) map[string]any {
	if errors.Is(cause, os.ErrPermission) {
		reason = "permission_denied"
	}
	return unavailableOwner(reason)
}

// The caller has observed this exact lease as busy. A bounded double read and
// the OS process creation identity exclude partial publication and PID reuse.
func activeRunError(lease io.Closer) *protocol.Error {
	owner := unavailableOwner("metadata_unavailable")
	f, ok := lease.(metadataFile)
	if ok {
		data, err := readRunOwner(f)
		if err != nil {
			owner = failedOwnerObservation("metadata_unavailable", err)
		}
		if err == nil && len(data) == 0 {
			owner = unavailableOwner("legacy_run")
		}
		var metadata runMetadata
		if err == nil && len(data) > 0 && json.Unmarshal(data, &metadata) == nil && metadata.Version == 1 && len(metadata.Generation) == 32 && metadata.PID > 0 {
			identity, identityErr := runProcessIdentity(metadata.PID)
			again, readErr := readRunOwner(f)
			if identityErr != nil {
				owner = failedOwnerObservation("process_unavailable", identityErr)
			} else if readErr != nil {
				owner = failedOwnerObservation("metadata_unavailable", readErr)
			} else if metadata.ExecutionID != "" && !protocol.ValidUUID(metadata.ExecutionID) || metadata.Command != "" && !project.ValidCommand(metadata.Command) {
				owner = unavailableOwner("metadata_unavailable")
			} else if identity == metadata.Identity && bytes.Equal(data, again) && (metadata.Kind == "foreground" || metadata.Kind == "managed" || metadata.Kind == "global") {
				var executionID, command any
				if metadata.ExecutionID != "" {
					executionID = metadata.ExecutionID
				}
				if metadata.Command != "" {
					command = metadata.Command
				}
				owner = map[string]any{"status": "verified", "kind": metadata.Kind, "pid": metadata.PID, "execution_id": executionID, "command": command, "reason": nil}
			} else {
				owner = unavailableOwner("state_changed")
			}
		}
	}
	e := fail("port_run_active")
	e.Details = map[string]any{"facts": map[string]any{"owner": owner}}
	return e
}

func clearRunOwner(lease io.Closer) {
	if f, ok := lease.(metadataFile); ok {
		_ = f.Truncate(1)
	}
}
