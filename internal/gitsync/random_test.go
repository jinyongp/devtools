package gitsync

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

var randomRuns atomic.Uint64

// TestRandomChanges lets both sides work at the same time. Nothing that one of
// them committed may be lost, and both must be equal afterwards. The seeds are
// fixed, and GITSYNC_TEST_SEED starts at another one.
func TestRandomChanges(t *testing.T) {
	first, _ := strconv.ParseUint(os.Getenv("GITSYNC_TEST_SEED"), 10, 64)
	// Windows starts processes slowly.
	runs := 6
	if runtime.GOOS == "windows" {
		runs = 1
	}
	for range runs {
		seed := first + randomRuns.Add(1)
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			randomChanges(t, seed)
		})
	}
}

func randomChanges(t *testing.T, seed uint64) {
	random := rand.New(rand.NewPCG(seed, 5))
	s := newSides(plainProject(t))
	s.sync()
	// commits are the new ones with the side that made them.
	commits := map[string]*project{}
	log := []string{}
	defer func() {
		if t.Failed() {
			t.Log(strings.Join(log, "\n"))
		}
	}()
	pick := func(list ...string) string { return list[random.IntN(len(list))] }
	branch := func() string { return pick("main", "topic", "a", "b", "a/inner", "c/d") }
	work := func(side string, p *project) {
		for range random.IntN(6) {
			line := ""
			switch random.IntN(16) {
			case 0, 1, 2, 3:
				line = fmt.Sprintf("write %s=%d", pick("x", "y", "sub/z", "new", "sub/new"), random.IntN(5))
			case 4, 5:
				line = "add --all"
			case 6, 7, 8:
				line = fmt.Sprintf("commit --quiet --all --message %s%d", side, random.IntN(1000))
			case 9:
				line = "switch --quiet --merge " + branch()
			case 10:
				line = "branch --force " + branch() + " " + branch()
			case 11:
				line = "branch --delete --force " + branch()
			case 12:
				line = "tag --force " + pick("v1", "v2", "v3") + " " + branch()
			case 13:
				line = "stash " + pick("push --quiet", "pop --quiet", "drop --quiet")
			case 14:
				line = pick("merge --no-edit ", "cherry-pick ", "rebase ") + branch()
			case 15:
				line = pick("merge --abort", "rebase --abort", "cherry-pick --abort", "reset --quiet", "reset --quiet --hard", "gc --quiet --prune=now", "pack-refs --all", "switch --quiet --detach")
			}
			log = append(log, side+": "+line)
			if strings.HasPrefix(line, "write ") {
				p.write(line[6:])
				continue
			}
			if p.try(strings.Fields(line)...) == nil && strings.HasPrefix(line, "commit") && p.try("symbolic-ref", "--quiet", "HEAD") == nil {
				commits[p.id("HEAD")] = p
			}
		}
	}
	for range 12 {
		clear(commits)
		work("here", s.project)
		work("there", s.there)
		// What is on a branch has to survive the exchange. Later commands can drop
		// a commit again.
		maps.DeleteFunc(commits, func(id string, p *project) bool { return !reachable(p, id) })
		result := s.sync()
		log = append(log, fmt.Sprintf("exchange: %+v", result))
		// A file can have been written again here with the same content.
		_ = s.try("update-index", "-q", "--refresh")
		// The fixed dates let "git gc" forget where HEAD came from.
		from := regexp.MustCompile(`(?m)^(HEAD detached (at|from) .*|Not currently on any branch\.)$`)
		compare(t, "after an exchange", from.ReplaceAllString(s.describe(), ""), from.ReplaceAllString(s.there.describe(), ""))
		s.sound()
		s.there.sound()
		for id := range commits {
			if !reachable(s.project, id) {
				t.Fatalf("the commit %s is lost", id)
			}
		}
	}
}

func reachable(p *project, id string) bool {
	output, err := p.command("for-each-ref", "--contains", id).Output()
	return err == nil && len(output) > 0
}
