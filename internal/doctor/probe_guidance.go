package doctor

import (
	"fmt"

	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/versionrange"
)

func evaluateProbe(result probeResult, tool project.Tool) probeResult {
	if result.reason != "version_token" {
		return result
	}
	if tool.VersionExact == "" && !versionrange.Observed(result.observed) {
		return probeResult{reason: "version_unreadable", detail: "invalid_semver_value"}
	}
	result.reason = "version_mismatch"
	if tool.MatchesVersion(result.observed) {
		result.reason = "version_match"
	}
	if tool.VersionExact != "" {
		result.observed = ""
	}
	return result
}

func versionProbeMessage(tool project.Tool, result probeResult) string {
	executable := "Executable " + tool.Executable
	switch result.reason {
	case "version_ambiguous":
		if result.detail == "both_streams" {
			return executable + " reported different version records in stdout and stderr."
		}
		return fmt.Sprintf("%s reported multiple distinct versions in %s.", executable, result.detail)
	case "version_unreadable":
		note := map[string]string{
			"stderr_requires_selection": "left stdout unrecognized and reported a version record in stderr",
			"missing_pattern_capture":   "exited successfully, but the configured pattern did not capture a version",
			"missing_json_field":        "exited successfully, but the configured JSON version field was missing",
			"json_version_not_string":   "returned a JSON version field that is not a string",
			"invalid_json":              "did not return a valid JSON document in the selected stream",
			"invalid_selector":          "has an invalid version output selector",
			"invalid_version_value":     "returned a version field that is empty, too long, or contains unsupported characters",
			"invalid_version_record":    "reported a version record with an invalid SemVer value",
			"invalid_semver_value":      "returned a version field outside the supported SemVer format",
			"no_version_record":         "exited successfully without a recognizable version record",
		}[result.detail]
		return executable + " " + note + "."
	case "probe_failed":
		if result.exitCode != 0 {
			return fmt.Sprintf("The version command for %s exited with code %d.", tool.Executable, result.exitCode)
		}
		return "The version command for " + tool.Executable + " could not be executed successfully."
	}
	explanation := map[string]string{
		"version_match":                      "satisfies the declared version requirement",
		"version_mismatch":                   "does not satisfy the declared version requirement",
		"deadline_exceeded":                  "could not be checked before the diagnosis deadline",
		"canceled":                           "was not checked because diagnosis was canceled",
		"timeout":                            "did not finish its version probe within 3s",
		"output_limit":                       "exceeded the combined 16 KiB version output limit",
		"executable_changed":                 "changed during the version check",
		protocol.ExecutableDependencyMissing: "could not start its version probe because its interpreter or runtime loader was unavailable",
	}[result.reason]
	return executable + " " + explanation + "."
}

func versionProbeRemedy(tool project.Tool, result probeResult) (protocol.Remedy, []string) {
	remedy := toolRemedy(result.reason)
	switch result.reason {
	case "version_mismatch":
		if tool.VersionExact != "" {
			remedy.Message = fmt.Sprintf("Select a version of %s that reports exactly %q in this execution environment, then retry the original command.", tool.Executable, tool.VersionExact)
			return remedy, []string{"version_exact"}
		}
		remedy.Message = fmt.Sprintf("Select a version of %s that satisfies %q in this execution environment, then retry the original command.", tool.Executable, tool.Version)
		return remedy, []string{"version"}
	case "version_ambiguous", "version_unreadable":
		remedy.Effect = "config_write"
		switch result.detail {
		case "missing_json_field", "json_version_not_string":
			remedy.Message = "Set version_output.json_pointer to the string containing the tool's own version in the selected stream."
			return remedy, []string{"version_output", "json_pointer"}
		case "missing_pattern_capture":
			remedy.Message = "Set version_output.pattern so its version capture group matches the tool's own version in the selected stream."
			return remedy, []string{"version_output", "pattern"}
		case "invalid_json":
			remedy.Message = "Set version_args to emit a JSON document in the selected stream, or change version_output to select the existing text version."
			return remedy, []string{"version_args"}
		case "stderr_requires_selection":
			remedy.Message = "If stderr contains the tool's own version, set version_output.stream to stderr. Otherwise use version_args to request version-only output."
			return remedy, []string{"version_output"}
		case "invalid_semver_value", "invalid_version_record":
			remedy.Message = "Select a SemVer value with version_output. To compare a vendor-specific version literally, replace version with version_exact and select its output field."
			return remedy, []string{"version_output"}
		}
		if selector := tool.VersionOutput; selector != nil {
			if selector.Pattern != "" {
				remedy.Message = "Narrow version_output.pattern to capture the tool's own version on one record in the selected stream."
				return remedy, []string{"version_output", "pattern"}
			}
			if selector.JSONPointer != "" {
				remedy.Message = "Set version_output.json_pointer to the field containing a supported version value."
				return remedy, []string{"version_output", "json_pointer"}
			}
			if result.reason == "version_ambiguous" {
				remedy.Message = "Set version_output.pattern or version_output.json_pointer to the tool's own version in the selected stream."
				return remedy, []string{"version_output"}
			}
			remedy.Message = "Select the stream containing the tool's own version with version_output.stream, or specify its field with version_output."
			return remedy, []string{"version_output", "stream"}
		}
		remedy.Message = "Use version_args to request version-only output, or set version_output to select the stream and field containing the tool's own version."
		return remedy, []string{"version_output"}
	case "probe_failed":
		if result.exitCode != 0 {
			remedy.Message = "Check which version flag this executable supports and correct version_args in the indicated tool declaration."
			return remedy, []string{"version_args"}
		}
		remedy.Message = "Check that this executable and its runtime can start in the selected environment. Check version_args for a supported version invocation."
		return remedy, []string{"executable"}
	case "output_limit":
		remedy.Message = "Use version-only arguments in version_args to keep the combined stdout and stderr below the 16 KiB limit."
		return remedy, []string{"version_args"}
	case "timeout":
		remedy.Message = "Check the version invocation in the selected environment and choose version_args that return within the 3s limit."
		return remedy, []string{"version_args"}
	case protocol.ExecutableDependencyMissing:
		return remedy, []string{"executable"}
	default:
		return remedy, nil
	}
}
