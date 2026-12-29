package tasks

import (
	"context"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
)

func TestCheckpointBoundaries(t *testing.T) {
	for n := -1; n <= 1; n++ {
		if checkpointDue(CheckpointMaxFrames+n, 0) != (n >= 0) || checkpointDue(0, CheckpointMaxTailBytes+int64(n)) != (n >= 0) {
			t.Fatal(n)
		}
	}
}

func TestCheckpointDoesNotBlockOrReplaceNewerSnapshot(t *testing.T) {
	s := fixture(t)
	call(t, s, "task.add", "", Object{"title": "initial"})
	call(t, s, "task.add", "", Object{"title": "append"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	earlier, e := s.ReadCurrent(ctx)
	if e != nil {
		t.Fatal(e)
	}
	v := earlier.observation.info.V3
	newerRevision := 0
	worker := progress.WithTimingObserver(ctx, func(timing progress.Timing) {
		if timing.Stage != "task.checkpoint" {
			return
		}
		_, e := s.Execute(ctx, Request{Action: "task.add", Body: Object{"title": "newer"}, Options: map[string]string{"request-id": ID()}})
		if e != nil {
			t.Fatal(e)
		}
		newer, e := s.ReadCurrent(ctx)
		if e != nil {
			t.Fatal(e)
		}
		newerRevision = newer.Revision
		s.checkpointAfterAppend(ctx, newer, newer.observation)
	})
	s.checkpointAfterAppend(worker, earlier, earlier.observation)
	snap, current, err := readMaterializedSnapshot(v.Snapshot, s.Profile)
	if err != nil || snap.Revision != newerRevision || newerRevision != earlier.Revision+1 {
		t.Fatal(err, snap.Revision, newerRevision)
	}
	full, err := loadCurrentFromWAL(*v)
	if err != nil || !sameJSON(current.Items, full.Items) || !sameJSON(current.Tracking, full.Tracking) {
		t.Fatal("checkpoint disagrees with replay", err)
	}
}
