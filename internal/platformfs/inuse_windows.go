package platformfs

import (
	"errors"
	"time"

	"golang.org/x/sys/windows"
)

// inUseLimit is longer than a virus scanner or an indexer usually has a file
// open, and short enough for a file that a running program keeps.
const inUseLimit = time.Second

// WhileInUse makes a change to a file, again when another program had it open
// for a moment.
func WhileInUse(change func() error) error {
	deadline := time.Now().Add(inUseLimit)
	for delay := 5 * time.Millisecond; ; delay = min(2*delay, 100*time.Millisecond) {
		err := change()
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) || time.Now().Add(delay).After(deadline) {
			return err
		}
		time.Sleep(delay)
	}
}
