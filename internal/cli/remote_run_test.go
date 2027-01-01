//go:build !windows

package cli

import "testing"

func TestExitStatus(t *testing.T) {
	for code, want := range map[int]int{0: 0, 1: 1, 130: 130, 255: 255, 0xc000013a: 130, 0xc0000005: 5, 256: 1, 0xffffffff: 255} {
		if got := exitStatus(code); got != want {
			t.Errorf("%#x: %d", code, got)
		}
	}
}
