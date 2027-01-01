package releasefile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jinyongp/devtools/internal/testfs"
)

func TestFetchVerifiedRejectsWhatTheChecksumDoesNotName(t *testing.T) {
	const name = "devtools_1.2.3_linux_amd64.tar.gz"
	right := Checksum([]byte("archive"))
	for checksum, valid := range map[string]bool{
		right + "  " + name + "\n":                           true,
		right + "  other.tar.gz\n":                           false,
		Checksum([]byte("damaged")) + "  " + name + "\n":     false,
		right + "  " + name + "\n" + right + "  other.zip\n": false,
		"": false,
	} {
		directory := testfs.TempDir(t)
		for file, body := range map[string]string{name: "archive", name + ".sha256": checksum} {
			if err := os.WriteFile(filepath.Join(directory, file), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if body, err := FetchVerified(t.Context(), directory, name); (err == nil) != valid || valid && string(body) != "archive" {
			t.Fatalf("%q: %q %v", checksum, body, err)
		}
	}
}

func TestReleasesAreReadWithHTTPSOnly(t *testing.T) {
	for _, address := range []string{"http://127.0.0.1:1/releases", "https://user@127.0.0.1:1/releases", "ftp://127.0.0.1", "releases"} {
		t.Setenv("DEVTOOLS_RELEASE_URL", address)
		if base, err := Base(); err == nil {
			t.Fatalf("accepted %q", base)
		}
	}
	for _, source := range []string{"http://127.0.0.1:1/releases", "https://127.0.0.1:1/releases?x=1"} {
		if _, err := Fetch(t.Context(), source, "version.txt", 10); err == nil || err.Error() != "release directory must use HTTPS" {
			t.Fatalf("%s: %v", source, err)
		}
	}
}
