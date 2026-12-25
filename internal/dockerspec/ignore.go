package dockerspec

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// ephemeral are the editor temporary files Compose Watch never syncs
// (compose pkg/watch/ephemeral.go), so the initial copy leaves them out too.
var ephemeral = []string{
	"**/*___jb_old___", "**/*___jb_tmp___", "**/.idea/**",
	"**/.#*", "**/#*#",
	"**/4913", "**/*~", "**/.*.swp", "**/.*.swx", "**/.*.swo", "**/.*.swn",
	"**/.*.kate-swp",
	"**/*-go-tmp-umask",
}

type pattern struct {
	re      *regexp.Regexp
	exclude bool
}

// matcher follows the .dockerignore rules Compose Watch applies to
// develop.watch.ignore: patterns are relative to the watched path, `**`
// spans directories, `!` re-includes, and a matching directory covers
// everything below it.
type matcher []pattern

func newMatcher(patterns []string) (matcher, error) {
	var m matcher
	for _, raw := range append(append([]string{}, ephemeral...), patterns...) {
		p := strings.TrimSpace(raw)
		exclude := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(p, "!")
		p = strings.Trim(path.Clean("/"+filepath.ToSlash(p)), "/")
		if p == "" || p == "." {
			continue
		}
		re, err := compile(p)
		if err != nil {
			return nil, fmt.Errorf("ignore pattern %q: %w", raw, err)
		}
		m = append(m, pattern{re: re, exclude: exclude})
	}
	return m, nil
}

func compile(p string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '*' && i+1 < len(p) && p[i+1] == '*':
			i++
			if i+1 < len(p) && p[i+1] == '/' {
				i++
				b.WriteString("(.*/)?")
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '[':
			end := strings.IndexByte(p[i:], ']')
			if end < 0 {
				return nil, fmt.Errorf("unterminated character class")
			}
			b.WriteString(p[i : i+end+1])
			i += end
		case c == '\\' && i+1 < len(p):
			i++
			b.WriteString(regexp.QuoteMeta(string(p[i])))
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// ignored reports whether rel (slash-separated, relative to the watched
// path) or one of its parent directories matches; the last matching
// pattern decides, as in .dockerignore.
func (m matcher) ignored(rel string) bool {
	result := false
	for _, p := range m {
		hit := false
		for candidate := rel; candidate != "." && candidate != ""; candidate = path.Dir(candidate) {
			if p.re.MatchString(candidate) {
				hit = true
				break
			}
		}
		if hit {
			result = !p.exclude
		}
	}
	return result
}

func (m matcher) reincludes() bool {
	for _, p := range m {
		if p.exclude {
			return true
		}
	}
	return false
}

// Filter leaves a path out when the watch rule or the .dockerignore of the
// build context does, as Compose Watch does.
type Filter struct {
	rule, build matcher
	// prefix is the watched path relative to the build context; empty when
	// the context's rules do not apply to it.
	prefix string
}

// Filter reads the ignore rules of a watched path.
func (s Sync) Filter() (Filter, error) {
	rule, err := newMatcher(s.Ignore)
	f := Filter{rule: rule}
	if err != nil || s.Build == nil {
		return f, err
	}
	switch base := path.Clean(s.Build.Path); {
	case base == ".":
		f.prefix = path.Clean(s.Path)
	case s.Path == base:
		f.prefix = "."
	case strings.HasPrefix(s.Path, base+"/"):
		f.prefix = strings.TrimPrefix(s.Path, base+"/")
	default:
		return f, nil
	}
	f.build, err = newMatcher(s.Build.Ignore)
	return f, err
}

// Ignored reports whether rel is left out, and whether everything below it
// is too: a `!` pattern may re-include something below an ignored directory.
func (f Filter) Ignored(rel string) (out, below bool) {
	if f.rule.ignored(rel) {
		out, below = true, !f.rule.reincludes()
	}
	if f.prefix != "" && f.build.ignored(path.Join(f.prefix, rel)) {
		out, below = true, below || !f.build.reincludes()
	}
	return out, below
}
