package values

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func previewBatch(t *testing.T, s ModernStore, c Change) Change {
	t.Helper()
	if c.Import != nil {
		c.Import.Preview = true
	} else {
		c.Bundle.Preview = true
	}
	out, e := s.Apply(context.Background(), c)
	if e != nil || out.Changed || out.ApplyToken == "" {
		t.Fatal("preview", e)
	}
	if c.Import != nil {
		c.Import.Preview = false
	} else {
		c.Bundle.Preview = false
	}
	c.IfMatch, c.RequestID = out.ApplyToken, testRequestID(t)
	return c
}

func TestBatchScopePreservesIndependentChangesAndRejectsPartialImport(t *testing.T) {
	ctx := context.Background()
	s := ModernStore{Directory: filepath.Join(privateTempDir(t), "profiles"), Profile: "app"}
	batch := func(content string, keys ...string) Change {
		return previewBatch(t, s, Change{Action: "import", Import: &BatchImport{Content: content, Variables: keys, Overwrite: true}})
	}
	a, b := batch("A=one", "A"), batch("B=two", "B")
	for _, c := range []Change{a, b} {
		if _, e := s.Apply(ctx, c); e != nil {
			t.Fatal(e)
		}
	}
	pending := batch("A=next\nC=third", "A", "C")
	winner := batch("A=winner", "A")
	if _, e := s.Apply(ctx, winner); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Apply(ctx, pending); e == nil || e.Code != "revision_conflict" {
		t.Fatal(e)
	}
	state, e := s.Read(ctx)
	if e != nil || state.Keys["C"] != nil || *state.Keys["A"].Common != "winner" {
		t.Fatal("partial change", e)
	}
	bundle := func(name string) Change {
		return previewBatch(t, s, Change{Action: "bundle.set", Bundle: &BundleChange{Name: name, Members: []string{"A"}}})
	}
	x, y := bundle("first"), bundle("other")
	for _, c := range []Change{x, y} {
		if _, e := s.Apply(ctx, c); e != nil {
			t.Fatal(e)
		}
	}
	rename := previewBatch(t, s, Change{Action: "bundle.rename", Bundle: &BundleChange{Name: "first", NewName: "new"}})
	if _, e := s.Apply(ctx, bundle("new")); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Apply(ctx, rename); e == nil || e.Code != "revision_conflict" {
		t.Fatal("rename race", e)
	}
}

func TestImportReclassificationNeedsANewPreview(t *testing.T) {
	root, _, master, _ := vaultSnapshotFixture(t, 0)
	s := ModernStore{Directory: filepath.Join(root, "profiles"), Profile: "app", Master: snapshotMaster(master, &atomic.Int32{})}
	first := previewBatch(t, s, Change{Action: "import", Import: &BatchImport{Content: "WEB=public"}})
	first.Import.Variables = []string{"WEB"}
	if _, e := s.Apply(context.Background(), first); e == nil || e.Code != "revision_conflict" {
		t.Fatal("published changed classification", e)
	}
	retry := first
	retry.IfMatch, retry.RequestID = "", ""
	second := previewBatch(t, s, retry)
	if second.IfMatch == first.IfMatch {
		t.Fatal("classification missing")
	}
	if r, e := s.Apply(context.Background(), second); e != nil || !r.Changed {
		t.Fatal(e)
	}
	first.Import.Preview = true
	if _, e := s.Apply(context.Background(), first); e == nil || e.Code != "revision_conflict" {
		t.Fatal("stale preview", e)
	}
}

func TestBatchScopeDoesNotCommitToSecretContent(t *testing.T) {
	root, _, master, _ := vaultSnapshotFixture(t, 0)
	s := ModernStore{Directory: filepath.Join(root, "profiles"), Profile: "app", Master: snapshotMaster(master, &atomic.Int32{})}
	c := Change{Action: "import", Import: &BatchImport{Content: "SECRET=synthetic"}}
	first := previewBatch(t, s, c)
	c.Import.Content = "SECRET=another"
	if previewBatch(t, s, c).IfMatch != first.IfMatch {
		t.Fatal("secret content influenced token")
	}
	var b strings.Builder
	for n := 0; n < 5000; n++ {
		fmt.Fprintf(&b, "S_%d=value\n", n)
	}
	c.Import.Content = b.String()
	request := previewBatch(t, s, c)
	result, e := s.Apply(context.Background(), request)
	if e != nil || !result.Changed || len(result.Items) != 5000 {
		t.Fatal("protected batch", e)
	}
	if r, e := s.Apply(context.Background(), request); e != nil || !r.Replayed {
		t.Fatal("batch replay", e)
	}
}
