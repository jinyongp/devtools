package values

import "encoding/json"

// BatchImport reads dotenv content into one layer of a profile.
type BatchImport struct {
	Bundle    string   `json:"bundle,omitempty"`
	Content   string   `json:"content"`
	Variables []string `json:"variables"`
	Overwrite bool     `json:"overwrite"`
	Preview   bool     `json:"preview"`
}

// MarshalJSON keeps the form earlier versions wrote. The fingerprint of a
// stored receipt covers it, and a retried request must still match.
func (b BatchImport) MarshalJSON() ([]byte, error) {
	type fields BatchImport
	return json.Marshal(struct {
		LayerOnly bool `json:"layer_only"`
		fields
	}{true, fields(b)})
}
