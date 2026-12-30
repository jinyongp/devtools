package maintenance

import "testing"

func TestValueLinksTransactionPathIsNarrow(t *testing.T) {
	if !validReplacementPath("value-links/0123456789abcdef0123456789abcdef.json") {
		t.Fatal("links target rejected")
	}
	for _, path := range []string{
		"value-links/app.json", "value-links/0123456789ABCDEF0123456789abcdef.json",
		"value-links/0123456789abcdef0123456789abcdef", "value-links/../0123456789abcdef0123456789abcdef.json",
		"value-links/0123456789abcdef0123456789abcdef.json/extra",
	} {
		if validReplacementPath(path) {
			t.Error("unsafe target admitted:", path)
		}
	}
}
