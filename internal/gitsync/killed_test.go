package gitsync

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const killedEnvironment = "GITSYNC_TEST_KILLED"

// TestExchangeToKill is an exchange in a process of its own for the next test.
func TestExchangeToKill(t *testing.T) {
	directories := strings.Split(os.Getenv(killedEnvironment), "\n")
	if len(directories) != 3 {
		t.Skip("only for another test")
	}
	s := &sides{project: &project{t: t, folder: directories[0]}, private: directories[1], copy: directories[2], exclude: []string{}}
	s.there = &project{t: t, folder: filepath.Join(s.copy, "files")}
	s.sync()
}

func TestKilledExchange(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	library := plainProject(t)
	// build returns a project with changes on both sides that do not conflict.
	build := func(t *testing.T) *sides {
		p := plainProject(t)
		p.lines("branch gone", "branch gone-there", "write y=stash0", "stash push --quiet --message zero")
		s := newSides(p)
		s.sync()
		s.lines("switch --quiet topic", "write here=1", "add here", "commit --quiet --message here", "switch --quiet main", "tag here", "branch --delete --force gone")
		s.there.git("clone", "--quiet", library.folder, "library")
		s.there.lines("write x=there", "commit --quiet --all --message there", "tag there", "branch --delete --force gone-there", "switch --quiet --create made",
			"write y=stash1", "stash push --quiet --message one", "write sub/z=staged", "add sub/z", "! merge topic~2", "write x=solved")
		return s
	}
	reference := build(t)
	started := time.Now()
	reference.sync()
	whole := time.Since(started)
	want := reference.describe()
	// Windows starts processes slowly.
	cuts := 24
	if runtime.GOOS == "windows" {
		cuts = 6
	}
	for cut := range cuts {
		t.Run(fmt.Sprint(cut), func(t *testing.T) {
			t.Parallel()
			s := build(t)
			command := exec.Command(executable, "-test.run=^TestExchangeToKill$")
			command.Env = append(os.Environ(), killedEnvironment+"="+s.folder+"\n"+s.private+"\n"+s.copy)
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			// Git commands that it started go on.
			time.Sleep(whole * time.Duration(cut+1) / time.Duration(cuts) * 3 / 2)
			_ = command.Process.Kill()
			_ = command.Wait()
			s.idle = true
			result := s.sync()
			// A file that the killed exchange wrote is new for Git.
			_ = s.try("update-index", "-q", "--refresh")
			if len(result.Saved)+len(result.HeadKept)+len(result.IndexKept)+len(result.StayedThere)+len(result.LeftHere)+len(result.LeftThere) != 0 {
				t.Fatalf("%+v", result)
			}
			compare(t, "here and as if nothing had happened", s.describe(), want)
			s.equal("here and there")
			compare(t, "the new repository", s.in("library").describe(), s.there.in("library").describe())
			s.in("library").sound()
			err := filepath.WalkDir(filepath.Dir(s.folder), func(path string, item fs.DirEntry, err error) error {
				if err == nil && (strings.HasSuffix(path, ".lock") || strings.HasPrefix(item.Name(), ".devtools-")) {
					t.Errorf("%s was left behind", path)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
