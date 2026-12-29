package values

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/jinyongp/devtools/internal/protocol"
)

func targetToken(t *testing.T, s ModernStore, key, env string) string {
	t.Helper()
	v, e := s.InspectTarget(context.Background(), env, key, "", "")
	if e != nil {
		t.Fatal(e)
	}
	return v.EditToken
}

func TestScopedManagedConcurrencyAndReplay(t *testing.T) {
	for _, protected := range []bool{false, true} {
		ctx := context.Background()
		s := ModernStore{Directory: filepath.Join(privateTempDir(t), "profiles"), Profile: "app"}
		kind := "variable.set"
		if protected {
			root, _, master, _ := vaultSnapshotFixture(t, 0)
			s.Directory = filepath.Join(root, "profiles")
			s.Master = snapshotMaster(master, &atomic.Int32{})
			kind = "secret.set"
		}
		var batch []Change
		for i := 0; i < 8; i++ {
			key := fmt.Sprint("K", i)
			value := fmt.Sprint("synthetic-", i)
			batch = append(batch, Change{Action: kind, Key: key, IfMatch: targetToken(t, s, key, ""), Value: &value, RequestID: testRequestID(t)})
		}
		type result struct {
			out ChangeResult
			e   *protocol.Error
		}
		results := make(chan result, 9)
		for _, c := range append(batch, batch[0]) {
			go func() {
				out, e := s.Apply(ctx, c)
				results <- result{out, e}
			}()
		}
		count := 0
		for range 9 {
			r := <-results
			if r.e != nil || !r.out.Changed {
				t.Fatal("apply", protected, r.e)
			}
			if r.out.Replayed {
				count++
			}
		}
		if count != 1 {
			t.Fatal("receipt count", count)
		}
		c := batch[0]
		c.IfMatch = targetToken(t, s, c.Key, "")
		if _, e := s.Apply(ctx, c); e == nil || e.Code != "request_conflict" {
			t.Fatal(e)
		}
		c = batch[0]
		c.RequestID = testRequestID(t)
		if _, e := s.Apply(ctx, c); e == nil || e.Code != "revision_conflict" {
			t.Fatal(e)
		}
	}
}

func TestScopedGenerateReusesRequestInput(t *testing.T) {
	ctx := context.Background()
	root, files, master, _ := vaultSnapshotFixture(t, 0)
	reader := bytes.NewReader(bytes.Repeat([]byte{0x51}, 32))
	s := ModernStore{Directory: filepath.Join(root, "profiles"), Profile: "app", Master: snapshotMaster(master, &atomic.Int32{}), generateReader: reader}
	c := Change{Action: "secret.generate", Key: "TOKEN", Generate: &GenerateChange{}, IfMatch: targetToken(t, s, "TOKEN", ""), RequestID: testRequestID(t)}
	paused := s
	paused.beforeCommit = func() {
		if _, e := setPublic(ctx, s, "changed"); e != nil {
			t.Fatal(e)
		}
	}
	first, e := paused.Apply(ctx, c)
	if e != nil || !first.Changed || reader.Len() != 0 || len(generatedToken(t, files, master, "")) != 43 {
		t.Fatal(e)
	}
	if replay, e := s.Apply(ctx, c); e != nil || !replay.Replayed {
		t.Fatal("receipt", e)
	}
}
