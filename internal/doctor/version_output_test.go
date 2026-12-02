package doctor

import (
	"testing"

	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/project"
)

func TestDetectVersionRecords(t *testing.T) {
	for _, tc := range []struct {
		name, executable, stdout, stderr, observed, reason string
	}{
		{"cold shim", "pnpm", "12.25.1\n", "! Corepack is about to download https://registry.npmjs.org/pnpm/-/pnpm-12.25.1.tgz\n", "12.25.1", "version_token"},
		{"notice number", "compiler", "4.0.0\n", "Compiler shim 3.7.2\n", "4.0.0", "version_token"},
		{"stderr version", "java", "", "openjdk version \"25.0.1\" 2025-10-21\nOpenJDK Runtime Environment (build 25.0.1+8)\n", "25.0.1", "version_token"},
		{"dated stdout version", "java", "openjdk 25.0.1 2025-10-21 LTS\nOpenJDK Runtime Environment (build 25.0.1+8)\n", "", "25.0.1", "version_token"},
		{"short stdout banner", "pwsh", "PowerShell 7.6.0\n", "", "7.6.0", "version_token"},
		{"unowned line in multi-line stdout", "compiler", "Launcher 3.7.2\nCompiler release R2026b\n", "", "", "version_unreadable"},
		{"native JSON version envelope", "cli", `{"schema_version":1,"ok":true,"data":{"commit":"18be96f","version":"0.0.0-test.1","protocol_version":26}}`, "", "0.0.0-test.1", "version_token"},
		{"flat JSON version", "cli", `{"helper":"3.7.2","version":"4.0.0"}`, "", "4.0.0", "version_token"},
		{"conflicting JSON version fields", "cli", `{"version":"3.7.2","ok":true,"data":{"version":"4.0.0"}}`, "", "", "version_ambiguous"},
		{"prefixed token", "go", "go version go1.27.4 linux/amd64", "", "1.27.4", "version_token"},
		{"versioned executable", "python3.15", "Python 3.15.2", "", "3.15.2", "version_token"},
		{"distributor metadata", "gcc", "gcc (Ubuntu 13.3.0-6ubuntu2~24.04.1) 13.3.0\nCopyright 2023", "", "13.3.0", "version_token"},
		{"dependency metadata", "curl", "curl 8.5.0 (x86_64-linux-gnu) libcurl/8.5.0 OpenSSL/3.0.13\nRelease-Date: 2023-12-06", "", "8.5.0", "version_token"},
		{"same version twice", "tool", "v3.7\n", "3.7.0\r\n", "3.7", "version_token"},
		{"competing streams", "tool", "4.0.0\n", "3.7.2\n", "", "version_ambiguous"},
		{"competing lines", "tool", "3.7.2\n4.0.0\n", "", "", "version_ambiguous"},
		{"unrecognized stdout", "tool", "Build rev R2026b\n", "3.7.2\n", "", "version_unreadable"},
		{"malformed version suffix", "git", "git version 2.53.1.windows.1\n", "", "", "version_unreadable"},
		{"malformed record with later number", "tool", "tool version 1.2.3foo\n2.0.0\n", "", "", "version_unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := detectVersion(tc.stdout, tc.stderr, tc.executable)
			if got.reason != tc.reason || got.observed != tc.observed {
				t.Fatalf("observed %q (%s), want %q (%s)", got.observed, got.reason, tc.observed, tc.reason)
			}
		})
	}
}

func TestSelectVersion(t *testing.T) {
	pattern := `(?m)^Release: (?P<version>\S+)$`
	for _, tc := range []struct {
		name, stdout, stderr string
		selector             configcontract.VersionOutput
		observed, detail     string
	}{
		{"selected stderr", "unrelated startup banner", "3.7.2\n", configcontract.VersionOutput{Stream: "stderr"}, "3.7.2", ""},
		{"text capture", "4.0.0", "Release: R2026b\r\nOther data\n", configcontract.VersionOutput{Stream: "stderr", Pattern: pattern}, "R2026b", ""},
		{"multiple captures", "Release: R2026b\nRelease: R2026c", "", configcontract.VersionOutput{Stream: "stdout", Pattern: pattern}, "", "stdout"},
		{"missing capture", "", "4.0.0", configcontract.VersionOutput{Stream: "stderr", Pattern: pattern}, "", "missing_pattern_capture"},
		{"quoted JSON key and array index", `{"other":0.42,"release/id":[{"~value":"v1.2.3"}]}`, "", configcontract.VersionOutput{Stream: "stdout", JSONPointer: "/release~1id/0/~0value"}, "v1.2.3", ""},
		{"duplicate JSON field", `{"release":"3.7.2","release":"4.0.0"}`, "", configcontract.VersionOutput{Stream: "stdout", JSONPointer: "/release"}, "", "invalid_json"},
		{"JSON missing field", `{"release":"3.7.2"}`, "", configcontract.VersionOutput{Stream: "stdout", JSONPointer: "/version"}, "", "missing_json_field"},
		{"JSON numeric field", `{"release":4.2}`, "", configcontract.VersionOutput{Stream: "stdout", JSONPointer: "/release"}, "", "json_version_not_string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := selectVersion(tc.stdout, tc.stderr, tc.selector, "tool")
			if got.observed != tc.observed || got.detail != tc.detail {
				t.Fatalf("observed %q, detail %q. Want %q, %q", got.observed, got.detail, tc.observed, tc.detail)
			}
		})
	}
}

func TestExactVersionComparisonKeepsOpaqueObservationPrivate(t *testing.T) {
	for _, tc := range []struct{ observed, expected, reason string }{
		{"R2026b", "R2026b", "version_match"},
		{"R2026c", "R2026b", "version_mismatch"},
	} {
		got := evaluateProbe(probeResult{reason: "version_token", observed: tc.observed}, project.Tool{VersionExact: tc.expected})
		if got.reason != tc.reason || got.observed != "" {
			t.Fatalf("unexpected version comparison: %+v", got)
		}
	}
}
