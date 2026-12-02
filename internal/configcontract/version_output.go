package configcontract

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jinyongp/devtools/internal/versionrange"
)

// VersionOutput selects the stream and, optionally, a specific version field.
// A nil selector leaves record detection to the version probe.
type VersionOutput struct {
	Stream      string `toml:"stream" json:"stream"`
	Pattern     string `toml:"pattern,omitempty" json:"pattern,omitempty"`
	JSONPointer string `toml:"json_pointer,omitempty" json:"json_pointer,omitempty"`
}

func (o VersionOutput) Valid() bool {
	if o.Stream != "stdout" && o.Stream != "stderr" || o.Pattern != "" && o.JSONPointer != "" {
		return false
	}
	if o.Pattern != "" {
		return VersionPattern(o.Pattern) != nil
	}
	if o.JSONPointer != "" {
		return versionPointer(o.JSONPointer) != nil
	}
	return true
}

func ValidExactVersion(value string) bool {
	return len(value) > 0 && len(value) <= versionrange.Limit && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

func VersionPattern(pattern string) *regexp.Regexp {
	if len(pattern) == 0 || len(pattern) > 4096 {
		return nil
	}
	expression, err := regexp.Compile(pattern)
	if err != nil || expression.NumSubexp() != 1 || expression.SubexpIndex("version") != 1 {
		return nil
	}
	return expression
}

var invalidPointerEscape = regexp.MustCompile(`~([^01]|$)`)
var pointerUnescape = strings.NewReplacer("~1", "/", "~0", "~")

func versionPointer(pointer string) []string {
	if len(pointer) > 4096 || !strings.HasPrefix(pointer, "/") || !utf8.ValidString(pointer) {
		return nil
	}
	parts := strings.Split(pointer[1:], "/")
	for i, part := range parts {
		if invalidPointerEscape.MatchString(part) {
			return nil
		}
		parts[i] = pointerUnescape.Replace(part)
	}
	return parts
}

// SelectVersionJSON reads one version string from a JSON document. Result
// details are fixed identifiers and never include the tool's output.
func SelectVersionJSON(body, pointer string) (string, string) {
	parts := versionPointer(pointer)
	if parts == nil {
		return "", "invalid_selector"
	}
	value, issue := decodeJSON([]byte(body), false)
	if issue != nil {
		return "", "invalid_json"
	}
	for _, part := range parts {
		switch node := value.(type) {
		case map[string]any:
			var exists bool
			value, exists = node[part]
			if !exists {
				return "", "missing_json_field"
			}
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(node) || strconv.Itoa(index) != part {
				return "", "missing_json_field"
			}
			value = node[index]
		default:
			return "", "missing_json_field"
		}
	}
	version, ok := value.(string)
	if !ok {
		return "", "json_version_not_string"
	}
	return version, ""
}

// VersionJSONRecords recognizes a version field at the top level or in a
// successful version response. Other fields need an explicit JSON Pointer.
func VersionJSONRecords(body string) []any {
	value, issue := decodeJSON([]byte(body), false)
	object, ok := value.(map[string]any)
	if issue != nil || !ok {
		return nil
	}
	var records []any
	if version, exists := object["version"]; exists {
		records = append(records, version)
	}
	if success, _ := object["ok"].(bool); success {
		if data, ok := object["data"].(map[string]any); ok {
			if version, exists := data["version"]; exists {
				records = append(records, version)
			}
		}
	}
	return records
}
