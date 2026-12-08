package services

import (
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/tasks"
)

func TestSingletonIndexReadsOnlyTheRequestedScopeAndFindsPreviousWriterLaunches(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	dir := privateTempDir(t)
	now := time.Now().UTC()
	target := Record{ID: tasks.ID(), Profile: "target", Directory: dir, Command: "web", State: "interrupted", CreatedAt: now, EndedAt: &now}
	unrelated := Record{ID: tasks.ID(), Profile: "other", Directory: dir, Command: "web", State: "running", CreatedAt: now}
	write := func(r Record) {
		t.Helper()
		// Direct publication models a writer that predates the index.
		if err := writePrivateContext(t.Context(), store.path(r.ID, "record.json"), r); err != nil {
			t.Fatal(err)
		}
	}
	read := func() []Record {
		t.Helper()
		records, err := store.singletonMetadata(t.Context(), target.Profile, dir, target.Command)
		if err != nil {
			t.Fatal(err)
		}
		return records
	}
	write(target)
	write(unrelated)
	if records := read(); len(records) != 1 || records[0].ID != target.ID {
		t.Fatalf("initial lookup = %#v", records)
	}

	path := store.path(unrelated.ID, "record.json")
	peerDisk, err := readDiskRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.WritePrivate(path, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if records := read(); len(records) != 1 || records[0].ID != target.ID {
		t.Fatalf("lookup opened another profile's record: %#v", records)
	}
	if err := tasks.WritePrivate(path, peerDisk); err != nil {
		t.Fatal(err)
	}

	late := target
	late.ID, late.State, late.EndedAt = tasks.ID(), "starting", nil
	write(late)
	if records := read(); len(records) != 2 {
		t.Fatalf("the previous writer's publication was hidden: %#v", records)
	}
	target.State = "stopped"
	write(target)
	if records := read(); len(records) != 1 || records[0].ID != late.ID {
		t.Fatalf("completed record remained a candidate: %#v", records)
	}
}

func TestSingletonIndexTracksPublicationAndRestoreWithinExistingDirectory(t *testing.T) {
	store := Store{Data: privateTempDir(t)}
	dir := privateTempDir(t)
	now := time.Now().UTC()
	prior := Record{ID: tasks.ID(), Profile: "target", Directory: dir, Command: "web", State: "interrupted", CreatedAt: now, EndedAt: &now}
	if err := store.RestoreRecord(t.Context(), prior); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteArchiveMarker(t.Context(), prior, tasks.ID(), now); err != nil {
		t.Fatal(err)
	}
	if err := removePrivateImage(t.Context(), store.path(prior.ID, "record.json")); err != nil {
		t.Fatal(err)
	}
	if err := store.PrepareSingletonIndex(t.Context()); err != nil {
		t.Fatal(err)
	}
	launch := prior
	launch.ID, launch.State, launch.EndedAt = tasks.ID(), "starting", nil
	lease, condition := store.prepareLaunchContext(t.Context(), launch)
	if condition != nil {
		t.Fatal(condition)
	}
	defer lease.unlockClose()
	index, valid := store.readSingletonIndex()
	membership, err := store.executionMembership(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !valid || index.Membership != membership || len(index.Scopes[singletonIdentity(prior.Profile, dir, prior.Command)]) != 1 {
		t.Fatalf("launch did not update the existing index: %#v", index)
	}
	if err := store.RestoreRecord(t.Context(), prior); err != nil {
		t.Fatal(err)
	}
	records, err := store.singletonMetadata(t.Context(), prior.Profile, dir, prior.Command)
	if err != nil || len(records) != 2 {
		t.Fatalf("restore within an unchanged directory set was hidden: %#v %v", records, err)
	}
}
