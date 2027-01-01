package remoterun

import (
	"crypto/rand"
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/platformfs"
)

// spareSize is enough for the records of an exchange of about 40000 files.
const spareSize = 8 << 20

// spare is a file that only takes room. A command that fills the disk would
// otherwise also stop the exchange after it, and every later one that removes
// its files again.
func (h home) spare() string { return filepath.Join(string(h), "spare") }

// useSpare frees the spare room when less than that is left. The file stays and
// tells that the room was there.
func (h home) useSpare() {
	if left, err := platformfs.Available(string(h)); err == nil && left < spareSize {
		_ = os.Truncate(h.spare(), 0)
	}
}

// keepSpare takes the spare room again, or what is left of it. The first time,
// commands must keep as much.
func (h home) keepSpare() {
	info, err := os.Lstat(h.spare())
	if err == nil && info.Size() == spareSize {
		return
	}
	if err != nil {
		if left, err := platformfs.Available(string(h)); err != nil || left < 2*spareSize {
			return
		}
	}
	// Some file systems store equal bytes without taking room.
	body := make([]byte, spareSize)
	_, _ = rand.Read(body)
	_ = os.WriteFile(h.spare(), body, 0600)
}
