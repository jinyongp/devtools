package services

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/tasks"
)

func TestBoundedLogCompactionStructural(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "output.log")
	stats := &logIOStats{}
	writer := &boundedLog{path: path, stats: stats}

	initial := bytes.Repeat([]byte{'a'}, logLogicalCap)
	if n, err := writer.Write(initial); err != nil || n != len(initial) {
		t.Fatalf("initial write: n=%d err=%v", n, err)
	}
	expected := append([]byte{}, initial...)
	for i := 0; i < 512; i++ {
		chunk := bytes.Repeat([]byte{byte(i)}, 4<<10)
		if n, err := writer.Write(chunk); err != nil || n != len(chunk) {
			t.Fatalf("write %d: n=%d err=%v", i, n, err)
		}
		expected = append(expected, chunk...)
	}
	// Compute the independent logical tail once. The writer still receives all
	// 512 append calls while the reference input grows to a bounded 3 MiB.
	expected = expected[len(expected)-logLogicalCap:]

	body, exists, err := (boundedLogStore{path: path}).snapshot(context.Background())
	if err != nil || !exists || !bytes.Equal(body, expected) {
		t.Fatalf("logical snapshot mismatch: len=%d exists=%v err=%v", len(body), exists, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > logPhysicalMax {
		t.Fatalf("physical log exceeded watermark: %d", info.Size())
	}

	stats.mu.Lock()
	appendBytes := stats.AppendBytes
	rewriteBytes := stats.RewriteBytes
	physicalReads := stats.PhysicalReads
	readBytes := stats.ReadBytes
	compactions := stats.Compactions
	stats.mu.Unlock()
	if compactions < 6 || compactions > 9 {
		t.Fatalf("unexpected compaction count: %d", compactions)
	}
	if appendBytes == 0 {
		t.Fatal("small writes never used append path")
	}
	if physicalReads != compactions || readBytes <= 0 || readBytes > compactions*logPhysicalMax {
		t.Fatalf("physical reads were not limited to compaction: reads=%d compactions=%d bytes=%d", physicalReads, compactions, readBytes)
	}
	if rewriteBytes >= int64(512*logLogicalCap) {
		t.Fatalf("rewrite amplification remained per-write: %d", rewriteBytes)
	}
}

func TestBoundedLogLargeWriteReturnsOriginalLength(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "output.log")
	writer := &boundedLog{path: path}
	payload := append(bytes.Repeat([]byte{'x'}, 2<<20), []byte("tail")...)
	n, err := writer.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("large write reported short write: n=%d want=%d err=%v", n, len(payload), err)
	}
	body, exists, err := (boundedLogStore{path: path}).snapshot(context.Background())
	if err != nil || !exists || len(body) != logLogicalCap || !bytes.HasSuffix(body, []byte("tail")) {
		t.Fatalf("large write logical tail: len=%d exists=%v err=%v", len(body), exists, err)
	}
}

func TestBoundedLogRejectsOversizePhysicalFile(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "output.log")
	if err := maintenance.Write(path, make([]byte, logPhysicalMax+1)); err != nil {
		t.Fatal(err)
	}
	store := boundedLogStore{path: path}
	if _, _, err := store.snapshot(context.Background()); err == nil {
		t.Fatal("oversize physical log was accepted by reader")
	}
	if _, err := store.write([]byte("more")); err == nil {
		t.Fatal("oversize physical log was silently compacted by writer")
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != logPhysicalMax+1 {
		t.Fatalf("corrupt physical log was modified: size=%d err=%v", info.Size(), err)
	}
}

func TestBoundedLogLockHonorsCancellation(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "output.log")
	store := boundedLogStore{path: path}
	if _, err := store.write([]byte("payload")); err != nil {
		t.Fatal(err)
	}
	release, err := acquireLogLock(context.Background(), path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, _, err := store.snapshot(ctx); err == nil {
		t.Fatal("shared log read crossed exclusive lock")
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("log lock cancellation waited too long: %v", elapsed)
	}
}

func TestCapturedLogWriterUnblocksWhenExecutionStops(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "output.log")
	release, err := acquireLogLock(t.Context(), path, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	writer := &boundedLog{ctx: ctx, path: path}
	done := make(chan error, 1)
	go func() {
		_, err := writer.Write([]byte("uncommitted output"))
		done <- err
	}()
	select {
	case err := <-done:
		release()
		t.Fatalf("writer crossed the exclusive lock: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		release()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		release()
		<-done
		t.Fatal("log writer stayed blocked after execution cancellation")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("canceled writer published its pending bytes: %v", err)
	}
}

func TestCapturedLogDrainDeadlineReportsIncompleteOutput(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(context.DeadlineExceeded)
	writer := &boundedLog{ctx: ctx, path: filepath.Join(privateTempDir(t), "output.log")}
	if n, err := writer.Write([]byte("pending output")); n != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected a drain timeout, got %d bytes and %v", n, err)
	}
}

func TestCapturedLogWriteSurvivesContentionWhileExecutionIsRunning(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "output.log")
	release, err := acquireLogLock(t.Context(), path, true)
	if err != nil {
		t.Fatal(err)
	}
	writer := &boundedLog{ctx: t.Context(), path: path}
	done := make(chan error, 1)
	go func() {
		_, err := writer.Write([]byte("late output"))
		done <- err
	}()
	select {
	case err := <-done:
		release()
		t.Fatalf("live execution lost its log write while waiting: %v", err)
	case <-time.After(executionFinalizeTimeout + 250*time.Millisecond):
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("log writer did not resume after release")
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "late output" {
		t.Fatalf("unexpected log bytes %q, %v", body, err)
	}
}

func TestCapturedExecutionCanPublishTerminalRecordDuringLogContention(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	record := Record{ID: tasks.ID(), Profile: "app", Directory: privateTempDir(t), Command: "web", Capture: true, State: "running", CreatedAt: time.Now().UTC()}
	if err := store.RestoreRecord(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	release, err := acquireLogLock(t.Context(), store.path(record.ID, "output.log"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	now := time.Now().UTC()
	record.EndedAt, record.State = &now, "exited"
	if err := store.RestoreRecord(ctx, record); err != nil {
		t.Fatalf("final record depended on a held log lock: %v", err)
	}
	got, condition := store.Status(ctx, record.ID)
	if condition != nil || got.State != "exited" || got.EndedAt == nil {
		t.Fatalf("terminal record was not observable: %+v, %v", got, condition)
	}
}

func TestRetireAndRestoreLogicalLog(t *testing.T) {
	data := privateTempDir(t)
	id := tasks.ID()
	store := Store{Data: data}
	if err := tasks.PrivateDir(filepath.Join(data, "processes", id)); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("z"), logLogicalCap)
	if _, err := store.logStore(id).write(payload); err != nil {
		t.Fatal(err)
	}
	seen := false
	exists, apiErr := store.RetireLog(context.Background(), id, func(body []byte) *protocol.Error {
		seen = bytes.Equal(body, payload)
		return nil
	})
	if apiErr != nil || !exists || !seen {
		t.Fatalf("retire: exists=%v seen=%v err=%v", exists, seen, apiErr)
	}
	if _, err := os.Stat(store.path(id, "output.log")); !os.IsNotExist(err) {
		t.Fatalf("retired log still exists: %v", err)
	}
	if apiErr := store.RestoreLog(context.Background(), id, payload); apiErr != nil {
		t.Fatal(apiErr)
	}
	body, exists, apiErr := store.LogSnapshot(context.Background(), id)
	if apiErr != nil || !exists || !bytes.Equal(body, payload) {
		t.Fatalf("restored snapshot: exists=%v err=%v", exists, apiErr)
	}
	if apiErr := store.RestoreLog(context.Background(), id, []byte("different")); apiErr == nil || apiErr.Code != "revision_conflict" {
		t.Fatalf("conflicting restore accepted: %v", apiErr)
	}
}
