package foldersync

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const killedEnvironment = "FOLDERSYNC_TEST_KILLED"

var killedRequest = Request{Rules: Rules{Exclude: []string{"/out/"}}, Outputs: []string{"out"}}

// TestExchangeToKill is an exchange in a process of its own for the next test.
func TestExchangeToKill(t *testing.T) {
	root := os.Getenv(killedEnvironment)
	if root == "" {
		t.Skip("only for another test")
	}
	sidesIn(t, root).sync(killedRequest)
}

// TestKilledExchange ends the process of both sides at many moments while they
// put hundreds of files in place.
func TestKilledExchange(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Each side changes, adds and deletes files of its own.
	build := func(t *testing.T) *sides {
		files, here, there := &strings.Builder{}, &strings.Builder{}, &strings.Builder{}
		for i := range 300 {
			fmt.Fprintf(files, "h%d/%d=1 t%d/%d=1 ", i%7, i, i%7, i)
			for _, side := range []struct {
				text *strings.Builder
				name string
			}{{here, "h"}, {there, "t"}} {
				switch i % 3 {
				case 0:
					fmt.Fprintf(side.text, "%s%d/%d=%s ", side.name, i%7, i, noise(uint64(i), 300))
				case 1:
					fmt.Fprintf(side.text, "-%s%d/%d ", side.name, i%7, i)
				case 2:
					fmt.Fprintf(side.text, "%s-new%d/%d=2 ", side.name, i%5, i)
				}
			}
			fmt.Fprintf(there, "out/%d=%d ", i%50, i)
		}
		s := newSides(t, files.String())
		s.sync(killedRequest)
		put(t, s.local.Folder, here.String())
		put(t, s.remote.Folder(), there.String())
		return s
	}
	reference := build(t)
	started := time.Now()
	reference.sync(killedRequest)
	whole := time.Since(started)
	want := list(t, reference.local.Folder)
	const cuts = 20
	for cut := range cuts {
		t.Run(fmt.Sprint(cut), func(t *testing.T) {
			t.Parallel()
			s := build(t)
			command := exec.Command(executable, "-test.run=^TestExchangeToKill$")
			command.Env = append(os.Environ(), killedEnvironment+"="+filepath.Dir(s.local.Folder))
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(whole * time.Duration(cut+1) / cuts * 3 / 2)
			_ = command.Process.Kill()
			_ = command.Wait()
			if result := s.sync(killedRequest); len(result.Kept) != 0 {
				t.Fatalf("false conflicts: %+v", result.Kept)
			}
			s.expect("here", s.local.Folder, want)
			s.expect("there", s.remote.Folder(), want)
			if result := s.sync(killedRequest); result.Sent+result.Received != 0 {
				t.Fatalf("not finished: %+v", result)
			}
			for directory, want := range map[string]string{s.local.Private: "lock lock.turnstile state", s.remote.Directory: "files lock lock.turnstile state"} {
				entries, err := os.ReadDir(directory)
				if err != nil {
					t.Fatal(err)
				}
				names := []string{}
				for _, entry := range entries {
					names = append(names, entry.Name())
				}
				if got := strings.Join(names, " "); got != want {
					t.Errorf("%s has %s", directory, got)
				}
			}
		})
	}
}
