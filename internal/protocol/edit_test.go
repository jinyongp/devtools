package protocol

import (
	"strings"
	"testing"
)

func TestEditConditionScopeAndMode(t *testing.T) {
	token := EditToken(false, 42, "task", "root", "profile", "generation", "target")
	for _, other := range []string{
		EditToken(true, 42, "task", "root", "profile", "generation", "target"),
		EditToken(false, 43, "task", "root", "profile", "generation", "target"),
		EditToken(false, 42, "value", "root", "profile", "generation", "target"),
		EditToken(false, 42, "task", "rootprofile", "", "generation", "target"),
		EditToken(false, 42, "task", "root", "profile", "replacement", "target"),
		EditToken(false, 42, "task", "root", "profile", "generation", "other"),
	} {
		if other == token || strings.Contains(other, "profile") {
			t.Fatal("token collision or exposed metadata")
		}
	}
	for _, pair := range [][2]string{{"42", token}, {"", token[1:]}, {"", token + "x"},
		{"", strings.Replace(token, "dvt1", "dvt2", 1)}, {"", strings.Replace(token, "42.", "042.", 1)},
		{"", strings.Repeat("a", 10000)}} {
		if _, e := ParseEditCondition(pair[0], pair[1]); e == nil || e.ExitCode != 2 {
			t.Fatal("invalid token accepted")
		}
	}
	for _, preview := range []bool{false, true} {
		v := EditToken(preview, 42, "task", "scope")
		c, e := ParseEditCondition("", v)
		if e != nil || c.Match != v || c.Position != 42 || c.Preview != preview {
			t.Fatal("invalid parsed condition", e)
		}
	}
	for _, rev := range []string{"", "42"} {
		c, e := ParseEditCondition(rev, "")
		if e != nil || c.Revision != rev || c.Match != "" {
			t.Fatal("legacy condition changed")
		}
	}
}
