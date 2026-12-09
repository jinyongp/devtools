//go:build linux

package netsetup

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// The kernel's own report of this process decides the expected value.
func TestLowPortCapabilityMatchesProcessStatus(t *testing.T) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Skip("process status is unavailable")
	}
	for _, line := range strings.Split(string(raw), "\n") {
		value, found := strings.CutPrefix(line, "CapEff:")
		if !found {
			continue
		}
		effective, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
		if err != nil {
			t.Fatal(err)
		}
		if want := effective&(1<<10) != 0; LowPortCapability() != want {
			t.Fatalf("LowPortCapability() = %v, CapEff = %s", !want, strings.TrimSpace(value))
		}
		return
	}
	t.Skip("process status has no effective capabilities")
}
