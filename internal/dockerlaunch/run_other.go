//go:build !linux

package dockerlaunch

import (
	"fmt"
	"io"
)

// Main runs the launcher, which exists only in Linux containers.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fmt.Fprintln(stderr, Failed+"runs only in Linux containers")
	return ExitCode
}
