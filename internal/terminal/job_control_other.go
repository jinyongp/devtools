//go:build !linux && !darwin

package terminal

import (
	"io"
	"os"
)

func ForwardedOutput(file *os.File) io.Writer { return file }

func InputInForeground(int) bool { return true }
