//go:build linux

// Command lockprobe measures task lock stages in disposable Linux benchmarks.
// Only externally selected perf fixtures can run this command.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jinyongp/devtools/internal/cli"
	"github.com/jinyongp/devtools/internal/progress"
)

func main() {
	dir, e := os.Getwd()
	marker, err := os.Lstat(".devtools-perf")
	if e != nil || err != nil || !marker.Mode().IsRegular() || os.Getenv("XDG_DATA_HOME") != filepath.Join(dir, "data") {
		os.Exit(2)
	}
	var mu sync.Mutex
	stages := map[string]int64{}
	ctx := progress.WithTimingObserver(context.Background(), func(t progress.Timing) {
		mu.Lock()
		defer mu.Unlock()
		stages[t.Stage] += t.Duration.Nanoseconds()
		if t.Stage == "task.reprepare" {
			stages["reevaluations"]++
		}
	})
	code := cli.New("bench", "bench").RunNative(ctx, os.Args[1:], cli.IO{In: os.Stdin, Out: os.Stdout, Err: os.Stderr})
	// VmHWM resets on exec, unlike ru_maxrss inherited from a large parent.
	if status, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(status), "\n") {
			var peak int64
			if n, _ := fmt.Sscanf(line, "VmHWM: %d kB", &peak); n == 1 {
				stages["maxrss_kib"] = peak
				break
			}
		}
	}
	b, err := json.Marshal(stages)
	if err != nil {
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "\nDEVTOOLS_PERF %s\n", b)
	os.Exit(code)
}
