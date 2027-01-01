// Package gitignore reads ignore patterns and matches paths against them the
// way Git does, without running Git.
package gitignore

import (
	"bytes"
	"strings"
)

// Result is the decision of one pattern file about one path.
type Result uint8

const (
	// None means no pattern matched, so a less specific file decides.
	None Result = iota
	Ignored
	// Kept means a negated pattern matched last.
	Kept
)

// Patterns holds the patterns of one file in their written order.
type Patterns struct {
	rules []rule
}

type rule struct {
	// text is the pattern for the comparisons that need no glob.
	text string
	glob []token
	kind uint8
	// base patterns contain no slash and match the last path element.
	base     bool
	dirOnly  bool
	negated  bool
	foldCase bool
}

const (
	kindLiteral uint8 = iota
	// kindSuffix is a star followed by literal text, such as *.log.
	kindSuffix
	kindGlob
)

var byteOrderMark = []byte("\xef\xbb\xbf")

// Parse reads the lines of an ignore file. Patterns Git can never match are
// dropped. foldCase compares ASCII letters as Git does with core.ignoreCase.
func Parse(data []byte, foldCase bool) Patterns {
	var p Patterns
	data = bytes.TrimPrefix(data, byteOrderMark)
	for len(data) > 0 {
		line, rest, found := bytes.Cut(data, []byte{'\n'})
		data = rest
		if found {
			line = bytes.TrimSuffix(line, []byte{'\r'})
		}
		line, _, _ = bytes.Cut(line, []byte{0})
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		if r, ok := parseRule(trimTrailingSpaces(string(line)), foldCase); ok {
			p.rules = append(p.rules, r)
		}
	}
	return p
}

// Empty reports whether the file decides nothing.
func (p Patterns) Empty() bool { return len(p.rules) == 0 }

// Match returns the decision for a slash-separated path relative to the
// directory the patterns belong to. Callers apply the rule that nothing below
// an ignored directory can be kept.
func (p Patterns) Match(path string, dir bool) Result {
	if len(p.rules) == 0 {
		return None
	}
	base := path[strings.LastIndexByte(path, '/')+1:]
	for i := len(p.rules) - 1; i >= 0; i-- {
		r := &p.rules[i]
		if r.dirOnly && !dir {
			continue
		}
		text := path
		if r.base {
			text = base
		}
		if r.match(text) {
			if r.negated {
				return Kept
			}
			return Ignored
		}
	}
	return None
}

// trimTrailingSpaces removes unescaped spaces at the end. Tabs stay.
func trimTrailingSpaces(line string) string {
	end := -1
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			if end < 0 {
				end = i
			}
			continue
		case '\\':
			i++
			if i == len(line) {
				return line
			}
		}
		end = -1
	}
	if end >= 0 {
		return line[:end]
	}
	return line
}

func parseRule(text string, foldCase bool) (rule, bool) {
	r := rule{foldCase: foldCase}
	text, r.negated = strings.CutPrefix(text, "!")
	text, r.dirOnly = strings.CutSuffix(text, "/")
	r.base = !strings.Contains(text, "/")
	text = strings.TrimPrefix(text, "/")
	if text == "" {
		return r, false
	}
	switch {
	case !hasGlob(text):
		r.kind, r.text = kindLiteral, text
	case r.base && text[0] == '*' && !hasGlob(text[1:]):
		r.kind, r.text = kindSuffix, text[1:]
	default:
		glob, ok := compile(text, !r.base, foldCase)
		if !ok {
			return r, false
		}
		r.kind, r.glob = kindGlob, glob
	}
	if foldCase {
		r.text = lower(r.text)
	}
	return r, true
}

func (r *rule) match(text string) bool {
	if r.foldCase {
		text = lower(text)
	}
	switch r.kind {
	case kindLiteral:
		return text == r.text
	case kindSuffix:
		return strings.HasSuffix(text, r.text)
	default:
		return matchGlob(r.glob, text)
	}
}

func hasGlob(text string) bool { return strings.ContainsAny(text, `*?[\`) }

// lower folds ASCII letters only, like Git.
func lower(text string) string {
	for i := 0; i < len(text); i++ {
		if c := text[i]; 'A' <= c && c <= 'Z' {
			b := []byte(text)
			for ; i < len(b); i++ {
				if 'A' <= b[i] && b[i] <= 'Z' {
					b[i] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return text
}
