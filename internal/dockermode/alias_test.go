package dockermode

import (
	"regexp"
	"strings"
	"testing"
)

func TestAliasForIsADistinctDNSLabel(t *testing.T) {
	long := strings.Repeat("a", 60)
	names := []string{"my-app", "my_app", "my__app", "app-", "app", "-", "_", "__", long + "bbbb", long + "cccc", long + "_b", strings.Repeat("a", 63), "123", "192"}
	seen := map[string]string{}
	for _, name := range names {
		alias := AliasFor(name)
		if !ValidAlias(alias) || len(alias) > 63 {
			t.Errorf("%q: %q is not a DNS label", name, alias)
		}
		if other, taken := seen[alias]; taken {
			t.Errorf("%q and %q share alias %q", name, other, alias)
		}
		seen[alias] = name
	}
	for _, name := range []string{"my-app", "app", strings.Repeat("a", 63)} {
		if AliasFor(name) != name {
			t.Errorf("%q changed to %q", name, AliasFor(name))
		}
	}
	for name, want := range map[string]string{"my_app": `^my-app-[0-9a-f]{6}$`, "my__app": `^my-app-[0-9a-f]{6}$`, "app-": `^app-[0-9a-f]{6}$`, "_": `^p-[0-9a-f]{6}$`, long + "bbbb": `^a{56}-[0-9a-f]{6}$`} {
		if !regexp.MustCompile(want).MatchString(AliasFor(name)) {
			t.Errorf("%q became %q", name, AliasFor(name))
		}
	}
}
