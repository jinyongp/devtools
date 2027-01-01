package values

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jinyongp/devtools/internal/protocol"
)

func TestBatchImportFillsOneLayer(t *testing.T) {
	root, _, master, _ := vaultSnapshotFixture(t, 0)
	s := ModernStore{Directory: filepath.Join(root, "profiles"), Profile: "app", Master: snapshotMaster(master, &atomic.Int32{})}
	ctx := context.Background()
	if _, e := s.Update(ctx, func(e *Editor) (bool, *protocol.Error) {
		return e.Set(Variable, "HOST", "", "common")
	}); e != nil {
		t.Fatal(e)
	}
	layers := func() *entry {
		t.Helper()
		state, e := s.Read(ctx)
		if e != nil {
			t.Fatal(e)
		}
		return state.Keys["HOST"]
	}

	request := previewBatch(t, s, Change{Action: "import", Env: "local", Import: &BatchImport{Content: "HOST=layer\nTOKEN=synthetic-private-value", Variables: []string{"HOST"}}})
	if len(layers().Envs) != 0 {
		t.Fatal("preview mutated storage")
	}
	result, e := s.Apply(ctx, request)
	if e != nil || !result.Changed {
		t.Fatal(result, e)
	}
	if encoded, _ := json.Marshal(result); strings.Contains(string(encoded), "synthetic-private-value") {
		t.Fatal("value leaked")
	}
	if host := layers(); *host.Common != "common" || host.Envs["local"] != "layer" {
		t.Fatal("the import changed another layer")
	}
	if replay, e := s.Apply(ctx, request); e != nil || !replay.Replayed {
		t.Fatal("retry", e)
	}

	// An existing value stays without overwrite, and a kind always.
	for _, c := range []Change{
		{Action: "import", Env: "local", Import: &BatchImport{Content: "HOST=next", Variables: []string{"HOST"}}},
		{Action: "import", Env: "local", Import: &BatchImport{Content: "NEW=value\nTOKEN=other", Variables: []string{"TOKEN"}, Overwrite: true}},
	} {
		if _, e := s.Apply(ctx, previewBatch(t, s, c)); e == nil || e.Code != "import_conflict" {
			t.Fatal("conflict accepted", e)
		}
	}
	if state, e := s.Read(ctx); e != nil || len(state.Keys) != 2 || state.Keys["HOST"].Envs["local"] != "layer" {
		t.Fatal("partial write", e)
	}
}

// Receipts store a fingerprint of the request as earlier versions wrote it.
func TestBatchImportKeepsItsStoredForm(t *testing.T) {
	got, err := json.Marshal(Change{Action: "import", RequestID: "id", Import: &BatchImport{Bundle: "web", Content: "A=1", Variables: []string{"A"}}})
	if want := `{"import":{"layer_only":true,"bundle":"web","content":"A=1","variables":["A"],"overwrite":false,"preview":false},"action":"import","key":"","env":"","revision":"","request_id":"id"}`; err != nil || string(got) != want {
		t.Fatalf("%s %v", got, err)
	}
}
