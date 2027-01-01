package foldersync

import (
	"context"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/testfs"
)

// testGit runs Git without the settings of this user and returns the names it
// prints.
func testGit(t *testing.T, options ...string) func(folder string, args ...string) []string {
	t.Helper()
	executable, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("git is required to compare with")
	}
	return func(folder string, args ...string) []string {
		t.Helper()
		command := exec.Command(executable, slices.Concat([]string{"-C", folder, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgSign=false", "-c", "core.autocrlf=false"}, options, args)...)
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
		output, err := command.Output()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, output)
		}
		return strings.FieldsFunc(string(output), func(r rune) bool { return r == 0 })
	}
}

// TestSelectionMatchesGit compares the selected files of random folders with
// those that Git lists, including repositories inside a repository.
func TestSelectionMatchesGit(t *testing.T) {
	global := filepath.Join(testfs.TempDir(t), "ignore")
	git := testGit(t, "-c", "core.excludesFile="+global)
	seed := uint64(time.Now().UnixNano())
	random := rand.New(rand.NewPCG(seed, 3))
	names := []string{"a", "b", "c", "a.log", "b.log", "build", "x y", "한글"}
	lines := []string{"a", "/a", "b/", "*.log", "!a.log", "!*.log", "build/", "!build/", "/b/*", "!/b/a", "a/b", "**/c", "c/**", "!c/a", "x y", "한글", "*", "!*/", "#a", ""}
	patterns := func() string {
		chosen := []string{}
		for range random.IntN(4) {
			chosen = append(chosen, lines[random.IntN(len(lines))])
		}
		return strings.Join(chosen, "\n") + "\n"
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for round := 0; round < 12 || time.Now().Before(deadline) && !testing.Short(); round++ {
		folder := testfs.TempDir(t)
		outer := patterns()
		write(global, outer)
		rules, want, tracked := Rules{}, []string{}, map[string][]string{}
		var fill func(directory string, depth int)
		fill = func(directory string, depth int) {
			for _, name := range names {
				path := filepath.Join(directory, name)
				switch choice := random.IntN(10); {
				case choice < 4:
					write(path, "1")
				case choice < 7 && depth < 3:
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
					fill(path, depth+1)
				}
			}
			if random.IntN(3) == 0 {
				write(filepath.Join(directory, ".gitignore"), patterns())
			}
		}
		fill(folder, 0)
		// The folder itself and some directories in it are repositories.
		roots := []string{""}
		err := filepath.WalkDir(folder, func(path string, item os.DirEntry, err error) error {
			if err == nil && item.IsDir() && path != folder && random.IntN(6) == 0 {
				relative, _ := filepath.Rel(folder, path)
				roots = append(roots, filepath.ToSlash(relative))
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		slices.Reverse(roots)
		for _, root := range roots {
			at := filepath.Join(folder, filepath.FromSlash(root))
			git(at, "init", "--quiet")
			own := patterns()
			write(filepath.Join(at, ".git", "info", "exclude"), own)
			git(at, "commit", "--quiet", "--allow-empty", "--message", "start")
			rules.Repositories = append(rules.Repositories, Repository{Root: root, Patterns: []byte(outer + own)})
			for _, name := range names {
				if info, err := os.Lstat(filepath.Join(at, name)); err == nil && info.Mode().IsRegular() && random.IntN(3) == 0 {
					git(at, "add", "--force", "--", name)
				}
			}
			for _, path := range git(at, "ls-files", "-z", "--cached", "--ignored", "--exclude-standard") {
				tracked[root] = append(tracked[root], joined(root, path))
			}
		}
		// Every other round finds the repositories itself.
		visited := roots
		if round%2 == 1 {
			known := rules.Repositories
			rules.Repositories, visited = nil, nil
			rules.Open = func(root string) (Repository, []string, error) {
				i := slices.IndexFunc(known, func(r Repository) bool { return r.Root == root })
				return known[i], git(filepath.Join(folder, filepath.FromSlash(root)), "ls-files", "-z", "--cached"), nil
			}
		}
		// Git names a repository in a repository with a slash and leaves its
		// content to that repository.
		var ask func(root string)
		ask = func(root string) {
			if rules.Open != nil {
				visited = append(visited, root)
			}
			for _, path := range git(filepath.Join(folder, filepath.FromSlash(root)), "ls-files", "-z", "--cached", "--others", "--exclude-standard") {
				if inner, ok := strings.CutSuffix(path, "/"); ok {
					ask(joined(root, inner))
				} else {
					want = append(want, joined(root, path))
				}
			}
		}
		ask("")
		// A tracked file is sent although a pattern matches.
		for _, root := range visited {
			want = append(want, tracked[root]...)
			if rules.Open == nil {
				rules.Tracked = append(rules.Tracked, tracked[root]...)
			}
		}
		slices.Sort(want)
		want = slices.Compact(want)

		selected, err := newScanner(context.Background(), folder).selected(rules, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, r := range selected {
			if r.Kind == File {
				got = append(got, r.Path)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("seed %d round %d\nselected: %q\nGit:      %q", seed, round, got, want)
		}
	}
}

func TestScanLeavesOutWhatIsIncomplete(t *testing.T) {
	folder := testfs.TempDir(t)
	one, two := TemporaryName(), TemporaryName()
	put(t, folder, "x=1 .devtools-notes=1 d/"+one+"=1 "+two+"/HEAD=1")
	for _, test := range []struct {
		later time.Duration
		left  bool
	}{{0, true}, {2 * abandoned, false}} {
		scan := newScanner(t.Context(), folder)
		scan.started = scan.started.Add(test.later)
		found, err := scan.selected(Rules{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		paths := []string{}
		for _, r := range found {
			paths = append(paths, r.Path)
		}
		if got := strings.Join(paths, " "); got != ".devtools-notes d x" {
			t.Fatalf("found %s", got)
		}
		for _, name := range []string{"d/" + one, two} {
			if exists(filepath.Join(folder, name)) != test.left {
				t.Fatalf("%s after %v", name, test.later)
			}
		}
	}
}
