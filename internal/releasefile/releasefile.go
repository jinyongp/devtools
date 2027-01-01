// Package releasefile reads published release files and verifies their
// checksums.
package releasefile

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// MaxImage bounds an archive and the executable in it.
const MaxImage = 256 << 20

func Checksum(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func ReadBounded(reader io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errors.New("release resource too large")
	}
	return body, nil
}

// Base returns the address of all releases.
func Base() (string, error) {
	base := os.Getenv("DEVTOOLS_RELEASE_URL")
	if base == "" {
		base = "https://github.com/jinyongp/devtools/releases"
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return "", errors.New("release URL must use HTTPS")
	}
	return strings.TrimRight(base, "/"), nil
}

// Fetch reads one file of a release directory, which is local or uses HTTPS.
func Fetch(ctx context.Context, source, name string, limit int64) ([]byte, error) {
	if strings.Contains(source, "://") {
		base, err := url.Parse(source)
		if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
			return nil, errors.New("release directory must use HTTPS")
		}
		req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(source, "/")+"/"+name, nil)
		if err != nil {
			return nil, err
		}
		client := http.Client{Timeout: 120 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || req.URL.User != nil || len(via) >= 10 {
				return errors.New("unsafe release redirect")
			}
			return nil
		}}
		response, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		if response.StatusCode != 200 {
			return nil, fmt.Errorf("release download status %d", response.StatusCode)
		}
		return ReadBounded(response.Body, limit)
	}
	file, err := os.Open(filepath.Join(source, name))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("regular release source required")
	}
	return ReadBounded(file, limit)
}

// FetchVerified reads an archive and the checksum file next to it, and returns
// the archive only when both match.
func FetchVerified(ctx context.Context, source, name string) ([]byte, error) {
	expected, err := Fetch(ctx, source, name+".sha256", 1024)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(expected))
	if len(fields) != 2 || fields[1] != name || len(fields[0]) != 64 {
		return nil, errors.New("invalid artifact checksum")
	}
	archive, err := Fetch(ctx, source, name, MaxImage)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(Checksum(archive), fields[0]) {
		return nil, errors.New("artifact checksum mismatch")
	}
	return archive, nil
}

// Unzip returns the executable of a release for Windows.
func Unzip(archive []byte) ([]byte, error) {
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, err
	}
	if len(reader.File) != 1 {
		return nil, errors.New("ZIP must contain exactly one executable")
	}
	file := reader.File[0]
	if file.Name != "devtools.exe" || !file.Mode().IsRegular() || file.Flags&1 != 0 || file.UncompressedSize64 == 0 || file.UncompressedSize64 > MaxImage {
		return nil, errors.New("invalid ZIP executable entry")
	}
	member, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer member.Close()
	return ReadBounded(member, MaxImage)
}
