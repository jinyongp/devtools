package tasks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
)

// The child exits without running defers. All injection points belong to
// the test binary, including the step between receipt and context publication.
func TestClaimCrashChild(t *testing.T) {
	stage := os.Getenv("DEVTOOLS_TEST_CLAIM_CRASH")
	if stage == "" {
		return
	}
	s := Store{Directory: os.Getenv("DEVTOOLS_TEST_CLAIM_DIRECTORY"), Profile: "test"}
	req := Request{Action: "run.claimed", Target: os.Getenv("DEVTOOLS_TEST_CLAIM_TASK"), Options: map[string]string{"request-id": os.Getenv("DEVTOOLS_TEST_CLAIM_ID")}}
	ctx := context.Background()
	s.commitV3 = func(appendWAL func() error) error {
		if stage == "pending" {
			os.Exit(86)
		}
		if err := appendWAL(); err != nil {
			return err
		}
		if stage == "wal" {
			os.Exit(86)
		}
		if stage == "receipt" {
			v, ok, err := resolveV3(s.Directory, s.Profile)
			if err != nil || !ok {
				t.Fatal("resolve", err)
			}
			m, exists, err := readPendingManifest(v)
			if err != nil || !exists || len(m.Contexts) != 1 {
				t.Fatal("manifest", err)
			}
			if err := finalizePendingRef(v, m.Receipt, m.FrameDigest); err != nil {
				t.Fatal(err)
			}
			os.Exit(86)
		}
		return nil
	}
	if _, err := s.Execute(ctx, req); err != nil {
		t.Fatal(err)
	}
	state, e := s.ReadCurrent(ctx)
	if e != nil {
		t.Fatal(e)
	}
	ctx = progress.WithTimingObserver(ctx, func(tm progress.Timing) {
		if tm.Stage == "task.checkpoint" && stage == "before-snapshot" {
			os.Exit(86)
		}
	})
	s.checkpointAfterAppend(ctx, state, state.observation)
	if stage == "after-snapshot" {
		os.Exit(86)
	}
	t.Fatal("crash step not reached")
}

func TestAbruptClaimPublication(t *testing.T) {
	for _, stage := range []string{"pending", "wal", "receipt", "before-snapshot", "after-snapshot"} {
		t.Run(stage, func(t *testing.T) {
			s := fixture(t)
			id := itemID(call(t, s, "task.add", "", Object{"title": "work"}))
			request := ID()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			child := exec.CommandContext(ctx, exe, "-test.run=^TestClaimCrashChild$")
			child.Env = append(os.Environ(), "DEVTOOLS_TEST_CLAIM_CRASH="+stage, "DEVTOOLS_TEST_CLAIM_DIRECTORY="+s.Directory, "DEVTOOLS_TEST_CLAIM_ID="+request, "DEVTOOLS_TEST_CLAIM_TASK="+id)
			var exit *exec.ExitError
			if err := child.Run(); !errors.As(err, &exit) || exit.ExitCode() != 86 {
				t.Fatal("child", err)
			}
			v, ok, err := resolveV3(s.Directory, s.Profile)
			if err != nil || !ok {
				t.Fatal("resolve", err)
			}
			before, _, err := readMaterializedSnapshot(v.Snapshot, s.Profile)
			if err != nil || (before.Revision == 3) != (stage == "after-snapshot") {
				t.Fatal("snapshot", before.Revision, err)
			}
			req := Request{Action: "run.claimed", Target: id, Options: map[string]string{"request-id": request}}
			first, e := s.Execute(ctx, req)
			if e != nil || (first["replayed"] == true) != (stage != "pending") || first["context_valid"] != true {
				t.Fatal("lost claim at retry", e)
			}
			again, e := s.Execute(ctx, req)
			if e != nil || again["replayed"] != true || again["context"] != first["context"] || str(first, "context") == "" {
				t.Fatal("duplicate claim", e)
			}
			scan, err := scanWAL(v.WAL, 0, true)
			if err != nil || len(scan.Frames) != 2 || scan.IncompleteTail {
				t.Fatal("claim WAL", err)
			}
			if _, exists, err := readPendingManifest(v); err != nil || exists {
				t.Fatal("pending manifest", err)
			}
			if entries, err := os.ReadDir(pendingRootPath(v)); err != nil || len(entries) != 0 {
				t.Fatal("pending data", err)
			}
			entries, err := os.ReadDir(v.Root)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".frame-") {
					t.Error("orphaned staged WAL frame")
				}
			}
			if err := os.Remove(v.Snapshot); err != nil {
				t.Fatal(err)
			}
			call(t, s, "run.checkpointed", str(objectValue(again["run"]), "id"), Object{"summary": "resumed"}, "context", str(first, "context"))
			full, err := loadCurrentFromWAL(v)
			current, e := s.ReadCurrent(ctx)
			if err != nil || e != nil || !sameJSON(full.Items, current.Items) || !sameJSON(full.Runs, current.Runs) {
				t.Fatal("replay disagrees after rebuilding snapshot", err, e)
			}
		})
	}
}
