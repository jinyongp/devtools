package values

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestPortableSnapshots(t *testing.T) {
	state := newState("shop")
	for _, env := range []string{"empty", "staging"} {
		if _, failure := state.CreateEnv(env); failure != nil {
			t.Fatal(failure)
		}
	}
	for _, e := range []PortableEntry{
		{Variable, "LEVEL", "", "two\nlines"}, {Variable, "LEVEL", "staging", ""}, {Variable, "ONLY", "staging", "one"}, {Secret, "TOKEN", "", "synthetic"},
	} {
		if _, failure := state.Set(e.Kind, e.Name, e.Env, e.Value); failure != nil {
			t.Fatal(failure)
		}
	}
	state.prerequisites = map[string]Prerequisite{"OLD": {Kind: Secret, Selected: true, HasSlot: true, Expired: true}}
	expiry := time.Unix(2_000_000_000, 0)
	original := &Snapshot{state: state, canInject: true, metadata: SnapshotMetadata{Selection: "web", EarliestExpiry: &expiry}}
	body, err := json.Marshal(original.Portable())
	if err != nil {
		t.Fatal(err)
	}
	var arrived Portable
	if err := json.Unmarshal(body, &arrived); err != nil {
		t.Fatal(err)
	}
	got, failure := arrived.Snapshot()
	if failure != nil {
		t.Fatal(failure)
	}
	if !reflect.DeepEqual(got.state.EnvNames(), state.EnvNames()) || !reflect.DeepEqual(got.state.Prerequisites(), state.Prerequisites()) {
		t.Errorf("%v %v", got.state.EnvNames(), got.state.Prerequisites())
	}
	for _, env := range []string{"", "empty", "staging", "unknown"} {
		want, wantFailure := state.Environment(env)
		values, failure := got.state.Environment(env)
		if !reflect.DeepEqual(values, want) || !reflect.DeepEqual(failure, wantFailure) {
			t.Errorf("environment %q has other values or another failure: %v, want %v", env, failure, wantFailure)
		}
	}
	metadata := got.Metadata()
	if !got.CanInject() || metadata.Selection != "web" || metadata.EarliestExpiry == nil || !metadata.EarliestExpiry.Equal(expiry) || metadata.Identity.Revision == "" {
		t.Errorf("%+v", metadata)
	}
}
