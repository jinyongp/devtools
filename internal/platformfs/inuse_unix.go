//go:build linux || darwin

package platformfs

// WhileInUse makes a change to a file. Files that other programs have open can
// be changed here.
func WhileInUse(change func() error) error { return change() }
