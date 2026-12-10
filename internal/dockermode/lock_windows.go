package dockermode

import "errors"

// ErrUnsupported reports that Docker mode services run only in the Linux image.
var ErrUnsupported = errors.New("Docker mode services run inside the official Linux image")

func lockSocket(string) (func(), error) { return nil, ErrUnsupported }
