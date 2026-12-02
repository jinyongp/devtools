package doctor

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/versionrange"
)

type versionRecords struct {
	value    string
	multiple bool
	invalid  bool
}

func (r *versionRecords) add(value string, exact bool) {
	if r.value == "" {
		r.value = value
	} else if exact && r.value != value || !exact && versionRecordIdentity(r.value) != versionRecordIdentity(value) {
		r.multiple = true
	}
}

func (r *versionRecords) addSemVer(value string) {
	if versionrange.Observed(value) {
		r.add(value, false)
	} else {
		r.invalid = true
	}
}

func versionRecordIdentity(value string) string {
	value = strings.TrimPrefix(value, "v")
	if strings.Count(value, ".") == 1 && !strings.ContainsAny(value, "-+") {
		return value + ".0"
	}
	return value
}

var executableVersionSuffix = regexp.MustCompile(`^-?[0-9]+(?:\.[0-9]+)*$`)
var productLabel = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.+-]*$`)
var versionLikeToken = regexp.MustCompile(`^v?[0-9]+\.[0-9]+[0-9A-Za-z.+_-]*$`)
var releaseDate = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

func versionExecutableName(path string) string {
	base := strings.ToLower(filepath.Base(path))
	for _, suffix := range []string{".exe", ".com", ".cmd", ".bat"} {
		if name, ok := strings.CutSuffix(base, suffix); ok {
			return name
		}
	}
	return base
}

func versionField(line string, names []string) string {
	line = strings.TrimSpace(line)
	if versionLikeToken.MatchString(line) {
		return line
	}
	label, rest, ok := strings.Cut(strings.ReplaceAll(line, "\t", " "), " ")
	if !ok {
		return ""
	}
	rest = strings.TrimSpace(rest)
	if strings.EqualFold(label, "version:") && versionLikeToken.MatchString(rest) {
		return rest
	}
	label = strings.ToLower(label)
	named := slices.ContainsFunc(names, func(name string) bool {
		suffix, sharesName := strings.CutPrefix(name, label)
		return sharesName && (suffix == "" || executableVersionSuffix.MatchString(suffix))
	})
	owned := named
	// A quoted version header names the product explicitly, including launchers
	// whose executable name differs from the product on the header.
	field, following, _ := strings.Cut(rest, " ")
	if strings.EqualFold(field, "version") || strings.EqualFold(field, "version:") {
		rest = strings.TrimSpace(following)
		owned = owned || productLabel.MatchString(label) && strings.HasPrefix(rest, `"`)
	}
	if !owned {
		return ""
	}
	if strings.HasPrefix(rest, "(") {
		_, after, closed := strings.Cut(rest, ")")
		if !closed || !strings.HasPrefix(after, " ") {
			return ""
		}
		rest = strings.TrimSpace(after)
	}
	field, _, _ = strings.Cut(rest, " ")
	if len(field) > 1 && strings.HasPrefix(field, `"`) && strings.HasSuffix(field, `"`) {
		field = field[1 : len(field)-1]
	}
	if !versionrange.Observed(field) && named && strings.HasPrefix(field, label) {
		field = strings.TrimPrefix(field, label)
	}
	if versionLikeToken.MatchString(field) {
		return field
	}
	return ""
}

// A version-only stdout banner may use the product's name instead of the
// executable's name. Dated release headings can precede runtime metadata.
func stdoutVersionBanner(line string, singleLine bool) string {
	fields := strings.Fields(line)
	if len(fields) < 2 || !productLabel.MatchString(fields[0]) || !versionLikeToken.MatchString(fields[1]) {
		return ""
	}
	if singleLine && len(fields) == 2 {
		return fields[1]
	}
	if (len(fields) == 3 || len(fields) == 4 && fields[3] == "LTS") && releaseDate.MatchString(fields[2]) {
		return fields[1]
	}
	return ""
}

func readVersionRecords(output string, names []string, stdout bool) versionRecords {
	var records versionRecords
	output = strings.TrimSpace(output)
	if strings.HasPrefix(output, "{") {
		for _, value := range configcontract.VersionJSONRecords(output) {
			version, _ := value.(string)
			records.addSemVer(version)
		}
		return records
	}
	lines := strings.Split(output, "\n")
	for i, line := range lines {
		value := versionField(line, names)
		if value == "" && stdout && i == 0 {
			value = stdoutVersionBanner(line, len(lines) == 1)
		}
		if value != "" {
			records.addSemVer(value)
		}
	}
	return records
}

func detectVersion(stdout, stderr string, names ...string) probeResult {
	stdout, stderr = strings.TrimPrefix(stdout, "\uFEFF"), strings.TrimPrefix(stderr, "\uFEFF")
	main := readVersionRecords(stdout, names, true)
	diagnostic := readVersionRecords(stderr, names, false)
	switch {
	case main.invalid || diagnostic.invalid && strings.TrimSpace(stdout) == "":
		return probeResult{reason: "version_unreadable", detail: "invalid_version_record"}
	case main.value != "" && diagnostic.value != "" && versionRecordIdentity(main.value) != versionRecordIdentity(diagnostic.value):
		return probeResult{reason: "version_ambiguous", detail: "both_streams"}
	case main.multiple:
		return probeResult{reason: "version_ambiguous", detail: "stdout"}
	case diagnostic.multiple:
		return probeResult{reason: "version_ambiguous", detail: "stderr"}
	case main.value != "":
		return probeResult{reason: "version_token", observed: strings.TrimPrefix(main.value, "v")}
	case diagnostic.value != "" && strings.TrimSpace(stdout) == "":
		return probeResult{reason: "version_token", observed: strings.TrimPrefix(diagnostic.value, "v")}
	case diagnostic.value != "":
		return probeResult{reason: "version_unreadable", detail: "stderr_requires_selection"}
	default:
		return probeResult{reason: "version_unreadable", detail: "no_version_record"}
	}
}

func selectVersion(stdout, stderr string, selector configcontract.VersionOutput, names ...string) probeResult {
	output := stdout
	if selector.Stream == "stderr" {
		output = stderr
	}
	output = strings.TrimPrefix(output, "\uFEFF")
	if selector.JSONPointer != "" {
		version, detail := configcontract.SelectVersionJSON(output, selector.JSONPointer)
		if detail != "" {
			return probeResult{reason: "version_unreadable", detail: detail}
		}
		if !configcontract.ValidExactVersion(version) {
			return probeResult{reason: "version_unreadable", detail: "invalid_version_value"}
		}
		return probeResult{reason: "version_token", observed: version}
	}
	var records versionRecords
	missing := "no_version_record"
	if selector.Pattern != "" {
		re := configcontract.VersionPattern(selector.Pattern)
		if re == nil {
			return probeResult{reason: "version_unreadable", detail: "invalid_selector"}
		}
		field := 2 * re.SubexpIndex("version")
		output = strings.ReplaceAll(output, "\r\n", "\n")
		for _, match := range re.FindAllStringSubmatchIndex(output, -1) {
			if match[field] == -1 {
				continue
			}
			value := output[match[field]:match[field+1]]
			if !configcontract.ValidExactVersion(value) {
				return probeResult{reason: "version_unreadable", detail: "invalid_version_value"}
			}
			records.add(value, true)
		}
		missing = "missing_pattern_capture"
	} else {
		records = readVersionRecords(output, names, selector.Stream == "stdout")
		records.value = strings.TrimPrefix(records.value, "v")
	}
	switch {
	case records.invalid:
		return probeResult{reason: "version_unreadable", detail: "invalid_version_record"}
	case records.multiple:
		return probeResult{reason: "version_ambiguous", detail: selector.Stream}
	case records.value == "":
		return probeResult{reason: "version_unreadable", detail: missing}
	default:
		return probeResult{reason: "version_token", observed: records.value}
	}
}
