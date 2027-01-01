package gitignore

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// names cover the characters that patterns treat specially.
var names = []string{"a", "b", "ab", "abc", "A", "Ab", "a.log", "b.LOG", "foo", "foo.txt", "#x", "!x", "x ", "x y", "[a]", "a]", "a-b", "-", "한글", "é.log", "build", "dist", ".env", ".a", "a*b", "a?b", "1", "9z", "foo[1]", "a^b"}

func TestMatchDecidesLikeGit(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("git is required to compare ignore rules")
	}
	root := t.TempDir()
	run := func(input string, args ...string) []byte {
		t.Helper()
		command := exec.Command(git, append([]string{"-C", root}, args...)...)
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		command.Stdin = strings.NewReader(input)
		output, err := command.Output()
		// check-ignore exits 1 when no path is ignored.
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
			err = nil
		}
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, output)
		}
		return output
	}
	run("", "init", "--quiet")
	paths, directories := fixturePaths(t, root)
	input := strings.Join(paths, "\x00") + "\x00"

	// Git 2.49 and older take two stars after literal text for directories, other
	// than their documentation says.
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("a**/foo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	older := len(run("a/abc/foo", "check-ignore", "--no-index", "--stdin")) > 0
	starsAfterText := regexp.MustCompile(`[^/!\n]\*\*`)

	seed := uint64(time.Now().UnixNano())
	random := rand.New(rand.NewPCG(seed, 1))
	deadline := time.Now().Add(1500 * time.Millisecond)
	for round := 0; round < 40 || time.Now().Before(deadline) && !testing.Short(); round++ {
		foldCase := round%3 == 2
		run("", "config", "core.ignoreCase", fmt.Sprint(foldCase))
		// One pattern per file name shows every pattern's own decision, because
		// Git reports only the last match.
		file := fixedPatterns(round)
		if file == "" {
			lines := []string{}
			for range 1 + random.IntN(4) {
				lines = append(lines, randomPattern(random))
			}
			file = strings.Join(lines, []string{"\n", "\r\n"}[random.IntN(2)]) + []string{"", "\n"}[random.IntN(2)]
		}
		if older && starsAfterText.MatchString(file) {
			continue
		}
		if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(file), 0600); err != nil {
			t.Fatal(err)
		}
		patterns := Parse([]byte(file), foldCase)
		// source, line, pattern and path for each input path.
		fields := strings.Split(string(run(input, "check-ignore", "--no-index", "--verbose", "--non-matching", "-z", "--stdin")), "\x00")
		if len(fields) != 4*len(paths)+1 {
			t.Fatalf("seed %d: unexpected check-ignore output for %q", seed, file)
		}
		for i, path := range paths {
			pattern := fields[4*i+2]
			want := None
			if fields[4*i] != "" {
				want = Ignored
				if strings.HasPrefix(pattern, "!") {
					want = Kept
				}
			}
			if got := decide(patterns, path, directories); got != want {
				t.Fatalf("seed %d, foldCase %v: %q for %q: got %d, Git %d (%q)", seed, foldCase, file, path, got, want, pattern)
			}
		}
	}
}

// decide applies Git's rule that an ignored parent decides for its content.
func decide(patterns Patterns, path string, directories map[string]bool) Result {
	for i := range path {
		if path[i] == '/' {
			if result := patterns.Match(path[:i], true); result == Ignored {
				return Ignored
			}
		}
	}
	return patterns.Match(path, directories[path])
}

func fixturePaths(t *testing.T, root string) ([]string, map[string]bool) {
	t.Helper()
	paths, directories := []string{}, map[string]bool{}
	create := func(path string, directory bool) {
		full := filepath.Join(root, filepath.FromSlash(path))
		if _, err := os.Lstat(full); err == nil {
			return
		}
		var err error
		if directory {
			err = os.Mkdir(full, 0700)
		} else {
			err = os.WriteFile(full, nil, 0600)
		}
		if err != nil {
			t.Logf("this file system cannot hold %q: %v", path, err)
			return
		}
		paths, directories[path] = append(paths, path), directory
	}
	for i, name := range names {
		create(name, i%2 == 0)
	}
	for _, parent := range append([]string{}, paths...) {
		if !directories[parent] {
			continue
		}
		for i, name := range names {
			if len(name) < 6 && i%3 != 1 {
				create(parent+"/"+name, i%2 == 1)
			}
		}
	}
	for _, parent := range append([]string{}, paths...) {
		if directories[parent] && strings.HasPrefix(parent, "a") && strings.Contains(parent, "/") {
			create(parent+"/foo", true)
			create(parent+"/foo/a.log", false)
			create(parent+"/b", false)
		}
	}
	return paths, directories
}

func fixedPatterns(round int) string {
	fixed := []string{
		"*.log\n!a.log\n", "/a\n", "a/\n", "a/**\n", "**/a\n", "a/**/b\n", "**\n!a\n", "*\n!a/\n!a/b\n", "a/*\n!a/foo\n",
		"# comment\n\\#x\n\\!x\n", "x \nx\\ \n", "!\n/\n//\n", "\xef\xbb\xbfa\n", "[a-c]\n", "[!a]\n", "[]a]\n", "[a\n", "a\\\n",
		"[[:alpha:]]\n", "[[:nope:]]\n", "a**/foo\n", "a/**b\n", "???\n", "한글\n", "??글\n", "[[:upper:]]*\n", "a*b*c*\n", "**/foo/**\n", "/**/b\n", "a/\\**/b\n",
	}
	if round < len(fixed) {
		return fixed[round]
	}
	return ""
}

func randomPattern(random *rand.Rand) string {
	pick := func(from []string) string { return from[random.IntN(len(from))] }
	pattern := pick([]string{"", "", "", "!", "/", "**/", "!/", "\\"})
	for i, parts := 0, 1+random.IntN(4); i < parts; i++ {
		if i > 0 && random.IntN(2) == 0 {
			pattern += pick([]string{"/", "/", "/**/", "**/", "/**", "//"})
		}
		switch random.IntN(3) {
		case 0:
			pattern += pick(names)
		case 1:
			pattern += pick([]string{"*", "?", "**", "[a-c]", "[!a]", "[^b]", "[A-Z]", "[]-]", "[a-]", "[[:alnum:]]", "[[:upper:]a]", "[\\]]", "[a", "[[:]", "[9-1]", "\\*", "\\", "***", "[B]"})
		default:
			pattern += pick([]string{"a", "b", "A", ".", "o", "f", "x", " ", "-"})
		}
	}
	return pattern + pick([]string{"", "", "", "/", " ", "\\ ", "\t", "/**", "/*"})
}

func TestMatchStaysFastForNestedStars(t *testing.T) {
	patterns := Parse([]byte(strings.Repeat("a*", 60)+"b\n"+strings.Repeat("**/a/", 40)+"b\n"), false)
	text := strings.Repeat("a/", 400) + strings.Repeat("a", 4000)
	started := time.Now()
	if patterns.Match(text, false) != None {
		t.Fatal("unexpected match")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("matching took %v", elapsed)
	}
}

func TestParseKeepsOnlyUsablePatterns(t *testing.T) {
	for _, file := range []string{"", "\n\n", "# only a comment\n", "!\n", "/\n", "[a\n", string(bytes.Repeat([]byte{0}, 3))} {
		if !Parse([]byte(file), false).Empty() {
			t.Errorf("%q has no usable pattern", file)
		}
	}
}
