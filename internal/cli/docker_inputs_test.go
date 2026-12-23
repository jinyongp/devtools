package cli

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/dockerspec"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
)

// A value the profile holds and the bundle leaves out is not called missing:
// storing it again would change nothing.
func TestDockerInputNamesTheBundleThatLeavesAValueOut(t *testing.T) {
	root, ctx := privateTempDir(t), context.Background()
	store := values.ModernStore{Directory: filepath.Join(root, "profiles"), Profile: "app"}
	if _, e := store.Update(ctx, func(s *values.Editor) (bool, *protocol.Error) {
		if _, e := s.Set(values.Variable, "URL", "", "https://api.invalid"); e != nil {
			return false, e
		}
		return s.Set(values.Variable, "REGION", "", "kr")
	}); e != nil {
		t.Fatal(e)
	}
	bundles, e := store.Inspect(ctx, "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e := store.Apply(ctx, values.Change{Action: "bundle.set", Bundle: &values.BundleChange{Name: "small", Members: []string{"URL"}}, Revision: bundles.Revision, RequestID: "11111111-1111-4111-8111-111111111111"}); e != nil {
		t.Fatal(e)
	}
	guide := []string{"docker", "compose", "-p", "p1", "exec", "devtools", "dvt"}
	definition := project.Command{Requirements: project.Requirements{Vars: []string{"REGION"}}}
	prepare := func(selection string) *protocol.Error {
		_, e := prepareDockerInput(ctx, guide, root, "app", "api", "", selection, dockerspec.Spec{}, definition, nil)
		return e
	}
	if e := prepare("all"); e != nil {
		t.Fatal(e)
	}
	e = prepare("small")
	if e == nil || e.Code != "value_missing" || e.Details["reason"] != "outside_selection" || !strings.Contains(e.Message, "value selection small leaves out") {
		t.Fatalf("outside the bundle: %+v", e)
	}
	if argv := e.Details["remedies"].([]protocol.Remedy)[0].Argv; !slices.Equal(argv, append(slices.Clone(guide), "bundle", "list")) {
		t.Fatalf("remedy %v", argv)
	}
}
