package gitignore

import "strings"

type token struct {
	kind uint8
	char byte
	set  *[256]bool
}

const (
	tokenChar uint8 = iota
	// tokenAny is a question mark: one byte except a slash.
	tokenAny
	// tokenSet is a bracket expression: one byte except a slash.
	tokenSet
	// tokenStar matches any bytes except a slash.
	tokenStar
	// tokenDeep matches any bytes, slashes included.
	tokenDeep
	// tokenDirs matches nothing or any number of whole directories: **/
	tokenDirs
)

// compile turns a pattern into tokens. Git compares bytes, so a question mark
// matches one byte of a multibyte character. It reports false for a pattern
// that can never match. paths selects the rules for patterns with a slash. With
// foldCase the compared text is lowercase. Git then folds plain characters and
// ranges, but neither escaped characters nor single letters in brackets.
func compile(pattern string, paths, foldCase bool) ([]token, bool) {
	tokens := []token{}
	// Git strips the literal start of a pattern before it looks at the stars, so
	// two stars after literal text count as whole directories there.
	literal := strings.IndexAny(pattern, `*?[\`)
	for i := 0; i < len(pattern); {
		switch c := pattern[i]; c {
		case '\\':
			if i+1 == len(pattern) {
				return nil, false
			}
			tokens = append(tokens, token{kind: tokenChar, char: pattern[i+1]})
			i += 2
		case '?':
			tokens = append(tokens, token{kind: tokenAny})
			i++
		case '[':
			set, next, ok := compileSet(pattern, i+1, foldCase)
			if !ok {
				return nil, false
			}
			set['/'] = false
			tokens = append(tokens, token{kind: tokenSet, set: set})
			i = next
		case '*':
			start := i
			for i < len(pattern) && pattern[i] == '*' {
				i++
			}
			whole := paths && i-start > 1 && (start == literal || pattern[start-1] == '/')
			switch {
			case whole && i == len(pattern), whole && strings.HasPrefix(pattern[i:], `\/`):
				tokens = append(tokens, token{kind: tokenDeep})
			case whole && pattern[i] == '/':
				tokens = append(tokens, token{kind: tokenDirs})
				i++
			default:
				tokens = append(tokens, token{kind: tokenStar})
			}
		default:
			tokens = append(tokens, token{kind: tokenChar, char: folded(c, foldCase)})
			i++
		}
	}
	return tokens, true
}

var classes = map[string]func(byte) bool{
	"alnum":  func(c byte) bool { return isLower(c) || isUpper(c) || isDigit(c) },
	"alpha":  func(c byte) bool { return isLower(c) || isUpper(c) },
	"blank":  func(c byte) bool { return c == ' ' || c == '\t' },
	"cntrl":  func(c byte) bool { return c < 0x20 || c == 0x7f },
	"digit":  isDigit,
	"graph":  func(c byte) bool { return c > 0x20 && c < 0x7f },
	"lower":  isLower,
	"print":  func(c byte) bool { return c >= 0x20 && c < 0x7f },
	"punct":  func(c byte) bool { return c > 0x20 && c < 0x7f && !isLower(c) && !isUpper(c) && !isDigit(c) },
	"space":  func(c byte) bool { return c == ' ' || c >= '\t' && c <= '\r' },
	"upper":  isUpper,
	"xdigit": func(c byte) bool { return isDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' },
}

func isLower(c byte) bool { return 'a' <= c && c <= 'z' }
func isUpper(c byte) bool { return 'A' <= c && c <= 'Z' }
func isDigit(c byte) bool { return '0' <= c && c <= '9' }

func folded(c byte, foldCase bool) byte {
	if foldCase && isUpper(c) {
		return c + 'a' - 'A'
	}
	return c
}

// compileSet reads a bracket expression whose content starts at i and returns
// the position after it.
func compileSet(pattern string, i int, foldCase bool) (*[256]bool, int, bool) {
	set := new([256]bool)
	negated := i < len(pattern) && (pattern[i] == '!' || pattern[i] == '^')
	if negated {
		i++
	}
	previous, first := byte(0), true
	for ; ; i++ {
		if i >= len(pattern) {
			return nil, 0, false
		}
		c := pattern[i]
		switch {
		case c == ']' && !first:
			if negated {
				for c := range set {
					set[c] = !set[c]
				}
			}
			return set, i + 1, true
		case c == '-' && previous != 0 && i+1 < len(pattern) && pattern[i+1] != ']':
			i++
			last := pattern[i]
			if last == '\\' {
				i++
				if i >= len(pattern) {
					return nil, 0, false
				}
				last = pattern[i]
			}
			for c := int(previous); c <= int(last); c++ {
				set[c] = true
				set[folded(byte(c), foldCase)] = true
			}
			// A range ends here, so a following dash is literal.
			c = 0
		case c == '[' && i+1 < len(pattern) && pattern[i+1] == ':':
			end := strings.IndexByte(pattern[i+2:], ']')
			if end < 0 {
				return nil, 0, false
			}
			name, found := strings.CutSuffix(pattern[i+2:i+2+end], ":")
			if !found {
				set['['] = true
				break
			}
			class := classes[name]
			if class == nil {
				return nil, 0, false
			}
			for c := range set {
				if class(byte(c)) {
					set[c] = true
					if name == "upper" {
						set[folded(byte(c), foldCase)] = true
					}
				}
			}
			i += 2 + end
			c = 0
		default:
			if c == '\\' {
				i++
				if i >= len(pattern) {
					return nil, 0, false
				}
				c = pattern[i]
			}
			set[c] = true
		}
		previous, first = c, false
	}
}

// matchGlob follows every token position that the text so far can reach, so the
// time stays proportional to both lengths for any pattern.
func matchGlob(tokens []token, text string) bool {
	var small [2][64]bool
	now, next := small[0][:], small[1][:]
	if len(tokens) >= len(small[0]) {
		now, next = make([]bool, len(tokens)+1), make([]bool, len(tokens)+1)
	}
	now, next = now[:len(tokens)+1], next[:len(tokens)+1]
	enter(tokens, now, 0)
	for i := 0; i < len(text); i++ {
		c, alive := text[i], false
		clear(next)
		for at, reached := range now[:len(tokens)] {
			if !reached {
				continue
			}
			alive = true
			t := tokens[at]
			switch {
			case t.kind == tokenDeep, t.kind == tokenStar && c != '/':
				enter(tokens, next, at)
			case t.kind == tokenDirs:
				next[at] = true
				if c == '/' {
					enter(tokens, next, at+1)
				}
			case t.kind == tokenChar && c == t.char, t.kind == tokenAny && c != '/', t.kind == tokenSet && t.set[c]:
				enter(tokens, next, at+1)
			}
		}
		if !alive {
			return false
		}
		now, next = next, now
	}
	return now[len(tokens)]
}

// enter marks a position and those behind tokens that can match nothing.
func enter(tokens []token, reached []bool, at int) {
	reached[at] = true
	for at < len(tokens) && tokens[at].kind >= tokenStar {
		at++
		reached[at] = true
	}
}
