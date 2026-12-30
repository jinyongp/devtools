// Package lazyregexp compiles a pattern when it is first used. Every command
// starts by initializing all packages, so a package-level pattern with a large
// repeat count otherwise slows down commands that never match it.
package lazyregexp

import (
	"regexp"
	"sync"
)

type Regexp struct {
	compile func() *regexp.Regexp
}

// New accepts the same patterns as regexp.MustCompile. An invalid pattern
// panics at the first match instead of at startup.
func New(pattern string) Regexp {
	return Regexp{sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(pattern) })}
}

func (r Regexp) MatchString(value string) bool { return r.compile().MatchString(value) }
