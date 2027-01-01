package gitsync

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestIndexReadsAndWritesLikeGit compares every form that Git writes with what
// Git lists, before and after this package writes the same entries.
func TestIndexReadsAndWritesLikeGit(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			options := []string{}
			if format != "sha1" {
				needs(t, 2, 29)
				options = append(options, "--object-format="+format)
			}
			r := newProject(t, options...)
			r.write("a=1 sub/b=1 sub/c=1 sub/deep/한글=1 very/long/path/that/needs/more/than/one/byte/of/length/in/the/fourth/version=1 x=1")
			r.git("add", "--all")
			r.git("commit", "--quiet", "--message", "one")
			r.git("switch", "--quiet", "--create", "other")
			r.write("x=2")
			r.git("commit", "--quiet", "--all", "--message", "two")
			r.git("switch", "--quiet", "main")
			r.write("x=3")
			r.git("commit", "--quiet", "--all", "--message", "three")
			if r.try("merge", "--quiet", "other") == nil {
				t.Fatal("expected a conflict")
			}
			r.write("new=1 later=1 a=2")
			r.git("add", "new")
			r.git("add", "--intent-to-add", "later")
			r.git("update-index", "--skip-worktree", "sub/b")
			r.git("update-index", "--assume-unchanged", "sub/c")
			path := filepath.Join(r.folder, ".git", "index")
			list := func() string {
				return r.git("ls-files", "--stage", "--debug", "-v") + r.git("status", "--porcelain=v2")
			}
			for _, version := range []string{"2", "3", "4"} {
				r.git("update-index", "--index-version", version)
				want := list()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				parsed, err := parseIndex(data, format)
				if err != nil {
					t.Fatalf("version %s: %v", version, err)
				}
				written := parsed.encode(format)
				if again, err := parseIndex(written, format); err != nil || !bytes.Equal(again.encode(format), written) {
					t.Fatalf("version %s: %v", version, err)
				}
				if err := os.WriteFile(path, written, 0600); err != nil {
					t.Fatal(err)
				}
				if got := list(); got != want {
					t.Fatalf("version %s\ngot:  %s\nwant: %s", version, got, want)
				}
				for cut := range len(data) {
					if _, err := parseIndex(data[:cut], format); err == nil {
						t.Fatalf("accepted %d of %d bytes", cut, len(data))
					}
				}
			}
			r.git("update-index", "--split-index")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := parseIndex(data, format); !errors.Is(err, errIndexForm) {
				t.Fatal(err)
			}
		})
	}
}
