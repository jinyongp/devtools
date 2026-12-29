package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
)

// Edit tokens are optimistic comparisons, never authority. The scope supplied
// by each owner must use physical identity and public metadata only.
type EditCondition struct {
	Revision string
	Match    string
	Position int
	Preview  bool
}

const EditTokenPattern = `^dvt1\.[ea]\.(0|[1-9][0-9]{0,18})\.[0-9a-f]{64}$`

var editToken = regexp.MustCompile(EditTokenPattern)

func ParseEditCondition(revision, match string) (EditCondition, *Error) {
	if match == "" {
		return EditCondition{Revision: revision}, nil
	}
	if revision != "" {
		return EditCondition{}, NewError("invalid_argument", "Choose either a whole revision or --if-match.", 2, nil)
	}
	if len(match) <= 91 {
		if parts := editToken.FindStringSubmatch(match); parts != nil {
			if n, err := strconv.Atoi(parts[1]); err == nil {
				return EditCondition{Match: match, Position: n, Preview: match[5] == 'a'}, nil
			}
		}
	}
	return EditCondition{}, NewError("invalid_argument", "Use the edit_token or apply_token from a current read or preview.", 2, nil)
}

// EditToken uses an unambiguous encoding, including the kind and position in
// the comparison. Owners recompute it from authoritative state before use.
func EditToken(preview bool, position int, domain string, scope ...string) string {
	kind := "e"
	if preview {
		kind = "a"
	}
	prefix := "dvt1." + kind + "." + strconv.Itoa(position) + "."
	raw, _ := json.Marshal(append([]string{prefix, domain}, scope...))
	sum := sha256.Sum256(raw)
	return prefix + hex.EncodeToString(sum[:])
}
