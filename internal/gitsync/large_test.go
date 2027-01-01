package gitsync

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// largeProject returns a project that uses Git LFS. It needs the real program,
// which CI has.
func largeProject(t *testing.T) *project {
	p := newProject(t)
	if err := os.WriteFile(filepath.Join(p.folder, ".gitattributes"), []byte("*.big filter=lfs diff=lfs merge=lfs -text\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

// useLarge sets Git LFS up as its installation does.
func useLarge(t *testing.T) {
	if exec.Command("git", "lfs", "version").Run() != nil {
		t.Skip("Git LFS is not installed")
	}
	home := t.TempDir()
	config := filepath.Join(home, ".gitconfig")
	settings, err := os.ReadFile(os.Getenv("GIT_CONFIG_GLOBAL"))
	if err == nil {
		err = os.WriteFile(config, append(settings, "[filter \"lfs\"]\n\tclean = git-lfs clean -- %f\n\tsmudge = git-lfs smudge -- %f\n\tprocess = git-lfs filter-process\n\trequired = true\n"...), 0600)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("HOME", home)
}

func TestLargeFiles(t *testing.T) {
	useLarge(t)
	build := func() *project {
		return largeProject(t).lines("write a.big=1 b.big=1 x=1", "add --all", "commit --quiet --message one",
			"switch --quiet --create topic", "write a.big=topic", "commit --quiet --all --message topic", "switch --quiet main",
			"write b.big=staged", "add b.big", "write b.big=changed")
	}
	s := follow(t, build,
		commands("commit", "write a.big=2 new.big=2", "add --all", "commit --quiet --message there"),
		commands("staged", "write a.big=3", "add a.big", "write a.big=4"),
		commands("stash", "stash push --quiet"),
		commands("other version", "switch --quiet topic"),
		commands("back", "switch --quiet main"),
		commands("pop", "stash pop --quiet --index"),
	)
	for _, p := range []*project{s.project, s.there} {
		if got := p.git("lfs", "fsck", "--objects"); !strings.Contains(got, "Git LFS fsck OK") {
			t.Fatal(got)
		}
	}
}

// TestLargeFilesThatAreNeeded checks that a copy gets no content that a server
// has or that the project excludes.
func TestLargeFilesThatAreNeeded(t *testing.T) {
	useLarge(t)
	p := largeProject(t).lines("write old.big=old x=1", "add --all", "commit --quiet --message old",
		"write old.big=pushed secret.big=s1", "add --all", "commit --quiet --message pushed", "update-ref refs/remotes/origin/main main",
		"write new.big=first", "add --all", "commit --quiet --message first", "write new.big=second secret.big=s2", "commit --quiet --all --message second")
	s := newSides(p)
	s.exclude = []string{"secret.big"}
	s.sync()
	kept := func(p *project) string {
		t.Helper()
		found := []string{}
		err := filepath.WalkDir(filepath.Join(p.folder, ".git", "lfs", "objects"), func(path string, item os.DirEntry, err error) error {
			if err == nil && item.Type().IsRegular() {
				data, readErr := os.ReadFile(path)
				found, err = append(found, strings.TrimSpace(string(data))), readErr
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(found)
		return strings.Join(found, " ")
	}
	if got := kept(s.project) + " | " + kept(s.there); got != "first old pushed s1 s2 second | first pushed second" {
		t.Fatal(got)
	}
	s.there.lines("write new.big=third", "commit --quiet --all --message third", "write new.big=fourth", "commit --quiet --all --message fourth")
	s.sync()
	if got := kept(s.project); got != "first fourth old pushed s1 s2 second third" {
		t.Fatal(got)
	}
	// What is gone here does not stop an exchange.
	if err := os.RemoveAll(filepath.Join(p.folder, ".git", "lfs", "objects")); err != nil {
		t.Fatal(err)
	}
	s.lines("write x=2", "commit --quiet --all --message x")
	s.sync()
	s.sound()
}
