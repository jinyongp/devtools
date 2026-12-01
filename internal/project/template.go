package project

import (
	"strings"

	"github.com/jinyongp/devtools/internal/protocol"
)

// Expand performs one pass; inserted values are always literal.
func Expand(input string, resolve func(string) (string, bool)) (string, *protocol.Error) {
	var out strings.Builder
	for len(input) > 0 {
		if strings.HasPrefix(input, "$${") {
			out.WriteString("${")
			input = input[3:]
			continue
		}
		if strings.HasPrefix(input, "${") {
			end := strings.IndexByte(input, '}')
			if end < 0 {
				return "", templateError()
			}
			value, ok := resolve(input[2:end])
			if !ok || strings.ContainsRune(value, 0) {
				return "", templateError()
			}
			out.WriteString(value)
			input = input[end+1:]
			continue
		}
		out.WriteByte(input[0])
		input = input[1:]
	}
	return out.String(), nil
}

// ExpandExec applies bindings to the argv declared in the project file.
func ExpandExec(args []string, bindings map[string]string) ([]string, *protocol.Error) {
	expanded := make([]string, len(args))
	for i, arg := range args {
		value, err := Expand(arg, func(ref string) (string, bool) {
			name, ok := strings.CutPrefix(ref, "bind.")
			if !ok {
				return "", false
			}
			value, found := bindings[name]
			return value, found
		})
		if err != nil {
			return nil, err
		}
		expanded[i] = value
	}
	return expanded, nil
}

func templateError() *protocol.Error {
	return protocol.NewError("binding_reference_error", "A binding reference is invalid or unavailable.", 3, nil)
}
