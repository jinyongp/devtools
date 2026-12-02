package project

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/versionrange"
)

// Requirements describe tool and value prerequisites for a project.
type Requirements struct {
	Tools map[string]Tool `toml:"tools,omitempty" json:"tools"`
	Vars  []string        `toml:"vars,omitempty" json:"vars"`
	Secs  []string        `toml:"secs,omitempty" json:"secs"`
}
type Tool struct {
	Executable    string                        `toml:"executable,omitempty" json:"executable"`
	Version       string                        `toml:"version,omitempty" json:"version"`
	VersionExact  string                        `toml:"version_exact,omitempty" json:"version_exact,omitempty"`
	VersionArgs   []string                      `toml:"version_args,omitempty" json:"version_args"`
	VersionOutput *configcontract.VersionOutput `toml:"version_output,omitempty" json:"version_output,omitempty"`
}

func (t Tool) Clone() Tool {
	t.VersionArgs = append([]string{}, t.VersionArgs...)
	if t.VersionOutput != nil {
		output := *t.VersionOutput
		t.VersionOutput = &output
	}
	return t
}

// WithDefaults returns the effective tool definition used by requirement checks.
func (t Tool) WithDefaults(name string) Tool {
	t = t.Clone()
	if t.Executable == "" {
		t.Executable = name
	}
	if t.VersionRequirement() != "" && len(t.VersionArgs) == 0 {
		t.VersionArgs = []string{"--version"}
	}
	return t
}

func (t Tool) VersionRequirement() string {
	if t.VersionExact != "" {
		return t.VersionExact
	}
	return t.Version
}

func (t Tool) MatchesVersion(observed string) bool {
	if t.VersionExact != "" {
		return t.VersionExact == observed
	}
	return versionrange.Matches(t.Version, observed)
}

// VersionProbeKey identifies which output is measured, independently of its
// expected value. Callers add the executable and execution environment.
func (t Tool) VersionProbeKey() string {
	raw, _ := json.Marshal([]any{t.VersionArgs, t.VersionOutput})
	return string(raw)
}

func VersionRequirementsIntersect(tools []Tool) bool {
	exact := ""
	var ranges []string
	for _, tool := range tools {
		if tool.VersionExact == "" {
			ranges = append(ranges, tool.Version)
			continue
		}
		if exact != "" && exact != tool.VersionExact {
			return false
		}
		exact = tool.VersionExact
	}
	if exact == "" {
		return versionrange.Intersects(ranges...)
	}
	for _, constraint := range ranges {
		if !versionrange.Matches(constraint, exact) {
			return false
		}
	}
	return true
}

func (t Tool) validVersionProbe() bool {
	if t.VersionOutput != nil && (t.VersionRequirement() == "" || !t.VersionOutput.Valid()) {
		return false
	}
	if t.VersionExact != "" {
		return t.Version == "" && configcontract.ValidExactVersion(t.VersionExact) &&
			t.VersionOutput != nil && (t.VersionOutput.Pattern != "" || t.VersionOutput.JSONPointer != "")
	}
	return t.Version == "" || versionrange.Valid(t.Version)
}

var requiredKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (r Requirements) Empty() bool { return len(r.Tools)+len(r.Vars)+len(r.Secs) == 0 }
func (r Requirements) Valid() bool {
	for name, t := range r.Tools {
		if !ValidProfile(name) || strings.ContainsRune(t.Executable, 0) || !t.validVersionProbe() || len(t.VersionArgs) > 32 || t.VersionRequirement() == "" && len(t.VersionArgs) > 0 {
			return false
		}
		for _, arg := range t.VersionArgs {
			if strings.ContainsRune(arg, 0) || len(arg) > 4096 {
				return false
			}
		}
	}
	vars := map[string]bool{}
	for _, k := range r.Vars {
		if !requiredKeyPattern.MatchString(k) {
			return false
		}
		vars[k] = true
	}
	for _, k := range r.Secs {
		if !requiredKeyPattern.MatchString(k) || vars[k] {
			return false
		}
	}
	return true
}

// Merge lets command-specific tools override project tools; key sets accumulate.
func (r Requirements) Merge(local Requirements) Requirements {
	out := Requirements{Tools: map[string]Tool{}}
	for k, v := range r.Tools {
		out.Tools[k] = v
	}
	for k, v := range local.Tools {
		out.Tools[k] = v
	}
	merge := func(a, b []string) []string {
		set := map[string]bool{}
		for _, k := range append(append([]string{}, a...), b...) {
			set[k] = true
		}
		out := []string{}
		for k := range set {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	out.Vars = merge(r.Vars, local.Vars)
	out.Secs = merge(r.Secs, local.Secs)
	return out
}
