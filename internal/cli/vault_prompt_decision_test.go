package cli

import (
	"testing"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/vault"
)

// The OS prompt is allowed for a person at a real terminal and nowhere else,
// unless the user chose explicitly. Each row states the expected decision from
// that policy, not from the implementation.
func TestAllowOSPromptDecision(t *testing.T) {
	rows := []struct {
		name     string
		options  map[string]string
		agent    bool
		ci       string
		format   presentation.Format
		terminal bool
		want     bool
		invalid  bool
	}{
		{name: "human terminal text", format: presentation.FormatText, terminal: true, want: true},
		{name: "pipe or redirect", format: presentation.FormatText, terminal: false, want: false},
		{name: "agent on a terminal", agent: true, format: presentation.FormatText, terminal: true, want: false},
		{name: "CI=1", ci: "1", format: presentation.FormatText, terminal: true, want: false},
		{name: "CI=true", ci: "TRUE", format: presentation.FormatText, terminal: true, want: false},
		{name: "CI=false is not CI", ci: "false", format: presentation.FormatText, terminal: true, want: true},
		{name: "json output", format: presentation.FormatJSON, terminal: true, want: false},
		{name: "--no-interactive on a terminal", options: map[string]string{"no-interactive": "true"}, format: presentation.FormatText, terminal: true, want: false},
		{name: "--interactive without a terminal", options: map[string]string{"interactive": "true"}, format: presentation.FormatJSON, terminal: false, agent: true, ci: "1", want: true},
		{name: "--interactive=false is not an opt-out of the default", options: map[string]string{"interactive": "false"}, format: presentation.FormatText, terminal: true, want: true},
		{name: "both selections", options: map[string]string{"interactive": "true", "no-interactive": "true"}, format: presentation.FormatText, terminal: true, invalid: true},
	}
	original := terminalStreams
	t.Cleanup(func() { terminalStreams = original })
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			terminalStreams = func(IO) bool { return row.terminal }
			t.Setenv("CI", row.ci)
			got, failure := allowOSPrompt(IO{}, Request{Options: row.options, Agent: row.agent, OutputFormat: row.format})
			if row.invalid {
				if failure == nil || failure.Code != "invalid_argument" {
					t.Fatalf("both selections accepted: %v", failure)
				}
				return
			}
			// Windows DPAPI has no prompt to allow, whatever was selected.
			want := row.want && vault.NativeBackend() != "dpapi"
			if failure != nil || got != want {
				t.Fatalf("allow=%v failure=%v, want %v", got, failure, want)
			}
		})
	}
}
