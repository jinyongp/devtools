package protocol

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

func TestValidUUIDMatchesItsPattern(t *testing.T) {
	const id = "01234567-89ab-4cDE-8fAB-0123456789aF"
	pattern := regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	if !ValidUUID(id) {
		t.Fatal("rejected a UUID", id)
	}
	values := []string{"", id[:35], id + "0", id + "\n", "\n" + id, " " + id[1:], strings.ReplaceAll(id, "-", ""), strings.Repeat("-", 36), strings.Repeat("a", 36), id[:34] + "\u00e9"}
	for i := range id {
		for _, c := range []byte("-/09:@AFG`afg\x00\n\xff") {
			values = append(values, id[:i]+string([]byte{c})+id[i+1:])
		}
	}
	for _, value := range values {
		if got, want := ValidUUID(value), pattern.MatchString(value); got != want {
			t.Errorf("%q: got %t, pattern %t", value, got, want)
		}
	}
}

func TestActionPreservesOnlyItsDeclaredStore(t *testing.T) {
	c := InvocationContext{IsolatedRoot: "/chosen", Profile: "p", Env: "", ProfileKnown: true, EnvKnown: true}
	a := LocalAction([]string{"devtools", "vault", "status"}, nil, "Inspect protection.", "read")
	r := a.Remedy(c)
	if strings.Join(r.Argv, " ") != "devtools --isolated-root /chosen vault status" {
		t.Fatal(r)
	}
	a.Relation = DestinationAction
	if len(a.Remedy(c).Argv) != 3 {
		t.Fatal("destination inherited caller root")
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "Profile") || strings.Contains(string(b), "Relation") {
		t.Fatal(string(b))
	}
}

func TestBindGuidancePreservesNestedActionsAndDestination(t *testing.T) {
	type check struct{ Remedies []Remedy }
	type report struct{ Checks []check }
	local := LocalAction([]string{"devtools", "vault", "status"}, nil, "Inspect.", "read").Remedy(InvocationContext{})
	destination := Action{Argv: []string{"devtools", "profile", "transfer", "prepare"}, Message: "On destination.", Effect: "value_write", Relation: DestinationAction}.Remedy(InvocationContext{})
	value := map[string]any{"report": report{Checks: []check{{Remedies: []Remedy{local, destination}}}}}
	bound := BindGuidance(value, InvocationContext{IsolatedRoot: "/B"})
	b, _ := json.Marshal(bound)
	if strings.Count(string(b), "--isolated-root") != 1 {
		t.Fatal(string(b))
	}
	original, _ := json.Marshal(value)
	if strings.Contains(string(original), "/B") {
		t.Fatal("binding mutated shared domain guidance")
	}
}

func TestRecoveryCompositionPreservesObservedEffects(t *testing.T) {
	for _, effect := range []string{"none", "committed", "partial", "unknown"} {
		cause := WithEffects(NewError("synthetic", "Safe condition.", 3, nil), effect)
		wrapped := NewError("requirements_failed", "Preparation failed.", 3, nil)
		PreserveRecovery(wrapped, cause)
		if Public(wrapped, "command run").Details["effects"] != effect {
			t.Fatal(effect, wrapped)
		}
	}
	e := WithEffects(NewError("storage_error", "Publication uncertain.", 1, nil), "unknown")
	if WithEffects(e, "partial").Details["effects"] != "unknown" {
		t.Fatal(e)
	}
}
