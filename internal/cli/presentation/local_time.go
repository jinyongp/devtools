package presentation

import (
	"strings"
	"time"
)

// LocalTime is how text shows a time: on this computer's clock, in the form of
// date --rfc-3339=seconds. It names its offset, so --since and --until accept
// it as it is shown.
func LocalTime(at time.Time) string { return at.Local().Format("2006-01-02 15:04:05-07:00") }

// projectLocalTimes shows recorded times on this computer's clock. Only the
// decoded text view changes; the public envelope keeps them as recorded.
func projectLocalTimes(command string, value any) {
	if strings.HasPrefix(command, "config ") {
		return // configuration is shown as written
	}
	switch value := value.(type) {
	case map[string]any:
		for key, item := range value {
			recorded, ok := item.(string)
			switch {
			case key == "env": // its names and values belong to the user
			case !ok:
				projectLocalTimes(command, item)
			case isTimeField(key):
				if at, err := time.Parse(time.RFC3339, recorded); err == nil {
					value[key] = LocalTime(at)
				}
			}
		}
	case []any:
		for _, item := range value {
			projectLocalTimes(command, item)
		}
	}
}

func isTimeField(name string) bool {
	switch name {
	case "time", "since", "until", "expires", "earliest_expiry", "not_after", "first_seen", "last_seen", "last_changed":
		return true
	}
	return strings.HasSuffix(name, "_at")
}
