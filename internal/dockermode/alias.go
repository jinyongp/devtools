package dockermode

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/jinyongp/devtools/internal/network"
)

// ValidAlias reports whether an instance alias is one DNS label, so a host
// template can use it.
func ValidAlias(alias string) bool {
	return network.ValidHost(alias) && !strings.Contains(alias, ".")
}

// AliasFor names the instance of a Compose project. A name that is already a
// DNS label stays as it is. Any other name is normalized and keeps a hash of
// the original, so two project names never share a host, its cookies or its
// dashboard session.
func AliasFor(project string) string {
	if ValidAlias(project) {
		return project
	}
	sum := sha256.Sum256([]byte(project))
	suffix := hex.EncodeToString(sum[:])[:6]
	var b strings.Builder
	for _, c := range strings.ToLower(project) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			b.WriteRune(c)
		} else if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
			b.WriteByte('-')
		}
	}
	name := b.String()
	if limit := 63 - 1 - len(suffix); len(name) > limit {
		name = name[:limit]
	}
	name = strings.TrimRight(name, "-")
	if name == "" {
		name = "p"
	}
	return name + "-" + suffix
}
