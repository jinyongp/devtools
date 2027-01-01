package cli

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// Bind documented template inputs for parser/schema checks without invoking
// handlers or mistaking example identities for existing resources.
func reviewedExampleTokens(t *testing.T, line string) []string {
	t.Helper()
	bindings := map[string]string{"REVISION": strings.Repeat("a", 64), "DIGEST": strings.Repeat("b", 64), "PROFILE_REVISION": "17", "INPUT_EXECUTION_ID": strings.Repeat("c", 32), "REMOTE_RUN_ID": strings.Repeat("d", 32), "CURSOR": "inspected-cursor", "VERSION": "0.38.0"}
	for i, key := range []string{"REQUEST_UUID", "PREVIOUS_REQUEST_UUID", "EXECUTION_ID", "WS_ID", "TASK_ID", "RUN_ID", "VALIDATION_ID", "BASIS_ID", "RECORD_ID", "RUNNER_ID", "RUNNER_INSTANCE_ID", "EXPOSURE_ID", "PLAN_ID", "CANDIDATE_ID", "ARCHIVE_ID", "PREREQ_TASK_ID", "PREREQ_WS_ID"} {
		bindings[key] = fmt.Sprintf("%08x-0000-4000-8000-000000000001", i+1)
	}
	tokens := regexp.MustCompile("'[^']*'|\"[^\"]*\"|[^[:space:]]+").FindAllString(line, -1)
	bindings["EDIT_TOKEN"] = "dvt1.e.17." + strings.Repeat("a", 64)
	bindings["APPLY_TOKEN"] = "dvt1.a.17." + strings.Repeat("b", 64)
	for i, token := range tokens {
		if len(token) >= 2 && (token[0] == '\'' && token[len(token)-1] == '\'' || token[0] == '"' && token[len(token)-1] == '"') {
			token = token[1 : len(token)-1]
		}
		if value, ok := bindings[token]; ok {
			token = value
		}
		tokens[i] = token
	}
	if len(tokens) > 2 && tokens[1] == "--format" {
		if tokens[2] != "auto" && tokens[2] != "json" && tokens[2] != "text" {
			t.Fatal("invalid root format", line)
		}
		tokens = append(tokens[:1], tokens[3:]...)
	}
	return tokens
}

func TestReviewedExamplesCoverEveryCanonicalCommand(t *testing.T) {
	a := testApp(t)
	if len(reviewedExamples) != len(a.commands) {
		t.Fatal("command/example coverage diverged")
	}
	count := 0
	for _, c := range a.commands {
		examples, ok := reviewedExamples[c.Name]
		if !ok || len(examples) == 0 {
			t.Fatal("missing reviewed examples", c.Name)
		}
		for i, e := range examples {
			if e.Purpose == "" || e.Command != commandExamples(c)[i] {
				t.Fatal(c.Name, e)
			}
			if operationIDPolicyFor(c) != nil && strings.Contains(e.Command, "--request-id REQUEST_UUID") {
				t.Fatal("ordinary example asks callers to generate an optional ID", c.Name, e)
			}
			count++
		}
	}
	if count != 370 {
		t.Fatal("reviewed example inventory changed without a contract update", count)
	}
}

func TestOperationHelpExplainsGeneratedIDsAndIdenticalRetries(t *testing.T) {
	app := testApp(t)
	_, help, _ := app.discovery("process stop", false)
	for _, want := range []string{"devtools process stop EXECUTION_ID", "Omit --request-id", "original ID and identical input", "entire response"} {
		if !strings.Contains(help, want) {
			t.Fatal("missing operation recovery guidance", want, help)
		}
	}
	if strings.Contains(help, "--request-id REQUEST_UUID") || strings.Contains(help, "Generate one fresh") {
		t.Fatal("help still requires UUID generation for a new stop", help)
	}
}

func TestProxyListHelpExplainsScopesWithoutMutationNoise(t *testing.T) {
	a := testApp(t)
	_, help, found := a.discovery("proxy list", false)
	if !found {
		t.Fatal("missing help")
	}
	for _, want := range []string{"All profiles and global routes", "One profile across its worktrees", "Global routes only", "Replace my-app with your profile name.", "Schema: devtools schema proxy list"} {
		if !strings.Contains(help, want) {
			t.Fatal(want, help)
		}
	}
	for _, bad := range []string{"Workflow:", "UUID", "JSON input example:", "Root options"} {
		if strings.Contains(help, bad) {
			t.Fatal("irrelevant help", bad, help)
		}
	}
	if strings.Count(help, "--isolated-root PATH") != 1 || strings.Index(help, "Examples:") > strings.Index(help, "Common options:") {
		t.Fatal(help)
	}
}
