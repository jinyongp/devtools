package prompt

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

// A question reaches a person at a real terminal and nobody else, unless the
// caller chose explicitly. Rows state that policy, not the implementation.
func TestAllowed(t *testing.T) {
	person := Conditions{Terminal: true, Text: true}
	with := func(change func(*Conditions)) Conditions {
		c := person
		change(&c)
		return c
	}
	for _, row := range []struct {
		name string
		c    Conditions
		ci   string
		want bool
	}{
		{"person at a terminal", person, "", true},
		{"no terminal", with(func(c *Conditions) { c.Terminal = false }), "", false},
		{"JSON output", with(func(c *Conditions) { c.Text = false }), "", false},
		{"agent", with(func(c *Conditions) { c.Agent = true }), "", false},
		{"CI=1", person, "1", false},
		{"CI=TRUE", person, "TRUE", false},
		{"CI=false is not CI", person, "false", true},
		{"--interactive for an agent in CI", with(func(c *Conditions) { c.Agent, c.Forced = true, true }), "true", true},
		{"--interactive without a terminal", with(func(c *Conditions) { c.Terminal, c.Forced = false, true }), "", false},
		{"--interactive with JSON", with(func(c *Conditions) { c.Text, c.Forced = false, true }), "", false},
		{"--no-interactive", with(func(c *Conditions) { c.Disabled = true }), "", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Setenv("CI", row.ci)
			if got := Allowed(row.c); got != row.want {
				t.Fatalf("Allowed = %v, want %v", got, row.want)
			}
		})
	}
}

// Input that is not a terminal is refused before anything is written.
func TestQuestionsNeedATerminal(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for name, in := range map[string]io.Reader{"none": nil, "reader": strings.NewReader("y\n"), "file": file} {
		var out strings.Builder
		s := Streams{In: in, Out: &out, Err: &out}
		if Available(s) {
			t.Fatalf("%s: available", name)
		}
		if _, err := Line(context.Background(), s, "Name: "); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s: Line returned %v", name, err)
		}
		if yes, err := Confirm(context.Background(), s, "Apply?"); yes || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s: Confirm returned %v, %v", name, yes, err)
		}
		if value, err := Secret(context.Background(), s, "Passphrase: ", 64); value != nil || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s: Secret returned %v", name, err)
		}
		if _, err := Select(context.Background(), s, Question{Notice: "Notice\n", Label: "Name", Choices: []Choice{{Label: "one"}}}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s: Select returned %v", name, err)
		}
		if out.Len() != 0 {
			t.Fatalf("%s: wrote %q", name, out.String())
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Secret(ctx, Streams{}, "Passphrase: ", 64); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Secret returned %v", err)
	}
}
