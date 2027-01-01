package platformfs

import "strings"

// IsDevice reports a name that Windows takes for a device instead of a file,
// also with an extension in its older versions.
func IsDevice(part string) bool {
	base, _, _ := strings.Cut(part, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	for _, prefix := range []string{"COM", "LPT"} {
		if strings.HasPrefix(base, prefix) {
			digit := strings.TrimPrefix(base, prefix)
			if len(digit) == 1 && digit[0] >= '1' && digit[0] <= '9' {
				return true
			}
			if digit == "¹" || digit == "²" || digit == "³" {
				return true
			}
		}
	}
	return false
}
