package remote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/releasefile"
)

// Build is the running devtools, which the remote side has to run as well.
type Build struct {
	Version, Commit string
	// Executable is the file of the running build, found when it is empty.
	Executable string
	// Cache keeps downloaded release files.
	Cache string
	// Sender identifies this computer and user.
	Sender string
}

var (
	releaseVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+([.-][0-9A-Za-z]+)*)?$`)
	plainToken     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// NoReleaseError reports a development build and a remote side that it does not
// run on. Nothing was published for it.
type NoReleaseError struct{ OS, Arch string }

func (e *NoReleaseError) Error() string {
	return "this development build of devtools does not run on " + e.OS + "/" + e.Arch
}

// DownloadError reports a release file that could not be read.
type DownloadError struct {
	Name string
	Err  error
}

func (e *DownloadError) Error() string { return "download " + e.Name + ": " + e.Err.Error() }
func (e *DownloadError) Unwrap() error { return e.Err }

func (b Build) released() bool { return releaseVersion.MatchString(b.Version) }

// stamp is what an executable tells about itself.
func (b Build) stamp() string { return token(b.Version) + "-" + token(b.Commit) }

// token keeps a name usable in paths and in every shell.
func token(text string) string {
	if plainToken.MatchString(text) {
		return text
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:6])
}

// identity names the directory of the build on the remote side. Development
// builds share a version, so the state of the file tells them apart.
func (b Build) identity() (string, error) {
	if b.released() {
		return b.stamp(), nil
	}
	path, err := b.executable()
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d\x00%d", b.Sender, path, info.Size(), info.ModTime().UnixNano()))
	return b.stamp() + "-" + hex.EncodeToString(sum[:8]), nil
}

func (b Build) executable() (string, error) {
	if b.Executable != "" {
		return b.Executable, nil
	}
	// Linux keeps the running file available even after an update replaced it.
	if runtime.GOOS == "linux" {
		return "/proc/self/exe", nil
	}
	return os.Executable()
}

// image returns the executable for an operating system and processor.
func (b Build) image(ctx context.Context, goos, arch string) ([]byte, error) {
	if goos == runtime.GOOS && arch == runtime.GOARCH {
		path, err := b.executable()
		if err != nil {
			return nil, err
		}
		return os.ReadFile(path)
	}
	if !b.released() {
		return nil, &NoReleaseError{OS: goos, Arch: arch}
	}
	name := "devtools_" + b.Version + "_" + goos + "_" + arch
	if goos == "windows" {
		archive, err := b.archive(ctx, name+".zip")
		if err != nil {
			return nil, err
		}
		return releasefile.Unzip(archive)
	}
	archive, err := b.archive(ctx, name+".tar.gz")
	if err != nil {
		return nil, err
	}
	return unpack(archive)
}

// archive returns a verified release file and keeps it for the next time.
func (b Build) archive(ctx context.Context, name string) ([]byte, error) {
	directory := filepath.Join(b.Cache, b.Version)
	if archive, err := releasefile.FetchVerified(ctx, directory, name); err == nil {
		return archive, nil
	}
	defer progress.Begin(ctx, "Downloading "+name)()
	base, err := releasefile.Base()
	if err != nil {
		return nil, &DownloadError{Name: name, Err: err}
	}
	archive, err := releasefile.FetchVerified(ctx, base+"/download/v"+b.Version, name)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &DownloadError{Name: name, Err: err}
	}
	b.keep(directory, name, archive)
	return archive, nil
}

// keep stores an archive and drops those of other versions. Without it the next
// use downloads the archive again, so errors do not matter.
func (b Build) keep(directory, name string, archive []byte) {
	if b.Cache == "" || os.MkdirAll(directory, 0700) != nil {
		return
	}
	if others, err := os.ReadDir(b.Cache); err == nil {
		for _, other := range others {
			if other.Name() != b.Version {
				_ = os.RemoveAll(filepath.Join(b.Cache, other.Name()))
			}
		}
	}
	// The checksum comes last. A partial pair does not verify.
	if writeWhole(filepath.Join(directory, name), archive) == nil {
		_ = writeWhole(filepath.Join(directory, name+".sha256"), []byte(releasefile.Checksum(archive)+"  "+name+"\n"))
	}
}

func writeWhole(path string, body []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(body)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// unpack returns the only file of a release archive.
func unpack(archive []byte) ([]byte, error) {
	plain, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	files := tar.NewReader(plain)
	header, err := files.Next()
	if err != nil {
		return nil, err
	}
	if header.Name != "devtools" || header.Typeflag != tar.TypeReg {
		return nil, errors.New("release must contain exactly one devtools executable")
	}
	body, err := releasefile.ReadBounded(files, releasefile.MaxImage)
	if err != nil {
		return nil, err
	}
	if _, err := files.Next(); err != io.EOF {
		return nil, errors.New("release must contain exactly one devtools executable")
	}
	return body, nil
}

// SenderID returns the identity of this computer and user, created once in a
// private directory.
func SenderID(directory string) (string, error) {
	path := filepath.Join(directory, "sender")
	for range 2 {
		body, err := os.ReadFile(path)
		if err == nil && senderID.Match(body) {
			return string(body), nil
		}
		if err == nil {
			// Something else is in the file.
			if err := os.Remove(path); err != nil {
				return "", err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		id := make([]byte, 8)
		// Read never fails.
		_, _ = rand.Read(id)
		file, err := os.CreateTemp(directory, ".sender-*")
		if err != nil {
			return "", err
		}
		_, err = file.WriteString(hex.EncodeToString(id))
		err = errors.Join(err, file.Close())
		// Link keeps the identity of another devtools that came first.
		if err == nil {
			err = os.Link(file.Name(), path)
		}
		_ = os.Remove(file.Name())
		if err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	body, err := os.ReadFile(path)
	return strings.TrimSpace(string(body)), err
}

var senderID = regexp.MustCompile(`^[0-9a-f]{16}$`)
