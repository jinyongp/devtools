package doctor

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
)

func TestMetadataAndVersionChecks(t *testing.T) {
	dir := privateTempDir(t)
	tool := doctorVersionFixture(t, dir)
	store := values.Store{Directory: filepath.Join(dir, "profiles"), Profile: "test"}
	_, e := store.Update(context.Background(), func(s *values.State) (bool, *protocol.Error) {
		if _, e := s.CreateEnv("dev"); e != nil {
			return false, e
		}
		if _, e := s.Set(values.Variable, "PORT", "", "3000"); e != nil {
			return false, e
		}
		return s.Set(values.Secret, "TOKEN", "dev", "fixture-secret")
	})
	if e != nil {
		t.Fatal(e)
	}
	state, e := store.Read(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	in := Input{Directory: dir, Env: "dev", State: state, Inject: true, Requirements: project.Requirements{Tools: map[string]project.Tool{"tool": {Executable: "./" + filepath.Base(tool), Version: "1.2.3"}}, Vars: []string{"PORT"}, Secs: []string{"TOKEN"}}}
	checks := CheckRequirements(context.Background(), in)
	for _, c := range checks {
		if c.Status != "pass" {
			t.Fatal(c)
		}
	}
	raw, _ := json.Marshal(checks)
	if strings.Contains(string(raw), "fixture-secret") || strings.Contains(string(raw), "3000") {
		t.Fatal("value or tool output leaked")
	}
	in.Env = ""
	checks = CheckRequirements(context.Background(), in)
	if checks[len(checks)-1].Status != "fail" {
		t.Fatal("env-only secret treated as common")
	}
	in.Requirements.Tools["tool"] = project.Tool{Executable: "./" + filepath.Base(tool), Version: "1.2.30"}
	checks = CheckRequirements(context.Background(), in)
	if checks[0].Status != "fail" {
		t.Fatal("prefix version accepted")
	}
	if strings.Contains(checks[0].Message, "version_mismatch") || !strings.Contains(checks[0].Message, "does not satisfy") || !strings.Contains(checks[0].Remedies[0].Message, "1.2.30") {
		t.Fatal("version correction is still a machine reason", checks[0])
	}
}
func TestProbeFailureAndCancellation(t *testing.T) {
	dir := privateTempDir(t)
	tool := doctorProbeFixture(t, dir, false)
	in := Input{Directory: dir, Requirements: project.Requirements{Tools: map[string]project.Tool{"tool": {Executable: tool, Version: "1.2.3"}}}}
	checks := CheckRequirements(context.Background(), in)
	raw, _ := json.Marshal(checks)
	if checks[0].Status != "fail" || strings.Contains(string(raw), "fixture-secret") {
		t.Fatal(checks)
	}
	if checks[0].Reason != "probe_failed" || checks[0].Remedies[0].Effect != "read" ||
		checks[0].Facts["probe_exit_code"] == nil || !strings.Contains(checks[0].Remedies[0].Message, "version_args") {
		t.Fatal(checks)
	}
	in.Requirements.Tools["tool"] = project.Tool{Executable: doctorProbeFixture(t, dir, true), Version: "1.2.3"}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	checks = CheckRequirements(ctx, in)
	if checks[0].Status != "unknown" || checks[0].Reason != "deadline_exceeded" || time.Since(start) > 4*time.Second {
		t.Fatal("probe did not cancel", checks)
	}
	if checks[0].Remedies[0].Effect != "read" || !strings.Contains(checks[0].Remedies[0].Message, "overall timeout") {
		t.Fatal(checks)
	}
}

func TestToolRecoveryReasons(t *testing.T) {
	for _, row := range []struct{ reason, effect, phrase string }{
		{"not_found", "system_write", "selected search environment"},
		{"not_executable", "system_write", "declared executable"},
		{"permission_denied", "system_write", "declared executable"},
		{"version_mismatch", "system_write", "version satisfying"},
		{"deadline_exceeded", "read", "overall timeout"},
		{"timeout", "read", "3s limit"},
		{"canceled", "read", "only when intended"},
		{"version_unreadable", "read", "version token"},
		{"probe_failed", "read", "exit successfully"},
		{"output_limit", "read", "16 KiB"},
		{"executable_changed", "read", "changed during diagnosis"},
		{"environment_unresolved", "read", "authentication or binding"},
		{"secret_search_environment", "read", "authentication or binding"},
	} {
		t.Run(row.reason, func(t *testing.T) {
			r := toolRemedy(row.reason)
			if r.Effect != row.effect || !strings.Contains(r.Message, row.phrase) || len(r.Argv) != 0 || len(r.RequiredInputs) != 0 {
				t.Fatal(r)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	checks := CheckRequirements(ctx, Input{Executable: "must-not-be-looked-up", Profile: "fixture"})
	if checks[0].Status != "unknown" || checks[0].Reason != "canceled" || checks[0].Remedies[0].Effect != "read" {
		t.Fatal(checks)
	}
	e := FailureFor(checks, protocol.InvocationContext{Kind: "direct", Name: "must-not-be-looked-up"})
	if e.Code != "canceled" || e.ExitCode != 130 || e.Details["remedies"].([]protocol.Remedy)[0].Effect != "read" {
		t.Fatal(e)
	}
	checks = CheckRequirements(context.Background(), Input{Executable: "must-not-be-looked-up", EnvironmentUnknown: "environment_unresolved"})
	if checks[0].Status != "unknown" || checks[0].Reason != "environment_unresolved" || checks[0].Remedies[0].Effect != "read" {
		t.Fatal(checks)
	}
}

func TestProbeTimeLimitKeepsFailWithReadRecovery(t *testing.T) {
	dir := privateTempDir(t)
	checks := CheckRequirements(context.Background(), Input{Directory: dir, Requirements: project.Requirements{Tools: map[string]project.Tool{"slow": {Executable: doctorProbeFixture(t, dir, true), Version: "1.2.3"}}}})
	if checks[0].Status != "fail" || checks[0].Reason != "timeout" || checks[0].Remedies[0].Effect != "read" || !strings.Contains(checks[0].Remedies[0].Message, "3s limit") {
		t.Fatal(checks)
	}
}
func TestBoundedProbeOutput(t *testing.T) {
	b := &limitedOutput{}
	stdout, stderr := probeStream{b, &b.stdout}, probeStream{b, &b.stderr}
	for _, stream := range []probeStream{stdout, stderr} {
		input := strings.Repeat("x", 12<<10)
		if n, e := stream.Write([]byte(input)); e != nil || n != len(input) {
			t.Fatalf("output writer returned %d, %v", n, e)
		}
	}
	if b.stdout.Len() != 12<<10 || b.stderr.Len() != 4<<10 || !b.truncated {
		t.Fatal("combined output bound")
	}
}

func TestFailureDoesNotSendTheUserThroughAnotherDiagnosis(t *testing.T) {
	checks := []Check{NewCheck("command_executable", "fail", "not_found", "The executable is missing.")}
	for _, inject := range []bool{false, true} {
		e := FailureFor(checks, protocol.InvocationContext{Kind: "command", Name: "web", Directory: "/project", Profile: "sample", Env: "", Bundle: "none", Mode: "foreground", Inject: inject, ProfileKnown: true, EnvKnown: true, BundleKnown: true})
		remedy := e.Details["remedies"].([]protocol.Remedy)[0]
		if len(remedy.Argv) != 0 || e.Details["target"].(map[string]any)["bundle"] != "none" {
			t.Fatal("failure lost scope or requires another diagnosis", e.Details)
		}
	}
}
