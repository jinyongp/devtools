package process

import (
	"testing"

	"golang.org/x/sys/windows"
)

// TestSurviveLogoff takes one event away from Go, and no other.
func TestSurviveLogoff(t *testing.T) {
	if err := SurviveLogoff(); err != nil {
		t.Fatal(err)
	}
	for event, want := range map[uintptr]uintptr{windows.CTRL_LOGOFF_EVENT: 1, windows.CTRL_C_EVENT: 0, windows.CTRL_BREAK_EVENT: 0, windows.CTRL_CLOSE_EVENT: 0, windows.CTRL_SHUTDOWN_EVENT: 0} {
		if got := answerLogoff(event); got != want {
			t.Errorf("event %d: %d, want %d", event, got, want)
		}
	}
}
