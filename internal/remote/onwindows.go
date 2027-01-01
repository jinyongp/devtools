package remote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
)

// Windows runs what ssh asks for with cmd.exe or with PowerShell, and only the
// user of that computer knows which one. Both find a program by a path that
// starts in the home directory, without quotes and with backslashes. They do not
// run a list of commands in the same way, so each one is a session of its own.

// errNotWindows reports that the shell of a host is none of Windows.
var errNotWindows = errors.New("the host does not run Windows")

// startWindows starts devtools on a host with Windows, and sends it first when
// the host does not have this build.
func (c *Client) startWindows(ctx context.Context, identity string, wait time.Duration, resend bool) (*Session, error) {
	folder := Home + "/bin/" + identity + "-Windows"
	directory := strings.ReplaceAll(folder, "/", `\`)
	if !resend {
		session, err := c.beginWindows(ctx, directory, wait)
		// Windows asks about some damaged programs in a window, and cmd.exe waits
		// until somebody closes it. The next question finds out whether the host
		// answers at all.
		stuck := errors.Is(err, errNoAnswer) && wait == loginWait
		if !unfollowed(err) && !stuck {
			return session, err
		}
	}
	arch, err := c.architecture(ctx, wait)
	if err != nil {
		return nil, err
	}
	image, err := c.Build.image(ctx, "windows", arch)
	if err != nil {
		return nil, err
	}
	finished := progress.Begin(ctx, "Sending devtools to "+c.Name)
	err = c.sendWindows(ctx, folder, directory, image)
	finished()
	if err != nil {
		return nil, err
	}
	session, err := c.beginWindows(ctx, directory, loginWait)
	if unfollowed(err) {
		err = errNoHello
	}
	return session, err
}

// beginWindows starts the devtools in a directory.
func (c *Client) beginWindows(ctx context.Context, directory string, wait time.Duration) (_ *Session, err error) {
	mark := newMark()
	s, _, leave, err := c.open(ctx, mark, directory+`\devtools.exe __remote serve `+c.Build.Sender+" "+mark, wait)
	if err != nil {
		return nil, err
	}
	defer func() { err = leave(err) }()
	if !s.greeted(c.Build) {
		return nil, errNoHello
	}
	return s, nil
}

// architecture asks for the processor. cmd.exe replaces the first name, and
// PowerShell the second one.
func (c *Client) architecture(ctx context.Context, wait time.Duration) (string, error) {
	mark := newMark()
	s, line, leave, err := c.open(ctx, mark, "echo "+mark+" %PROCESSOR_ARCHITECTURE% $env:PROCESSOR_ARCHITECTURE", wait)
	if unfollowed(err) {
		return "", errNotWindows
	}
	if err != nil {
		return "", err
	}
	// PowerShell writes each word on its own line.
	rest, err := io.ReadAll(io.LimitReader(s, noiseLimit))
	if err = leave(err); err != nil {
		return "", err
	}
	s.Close()
	words := strings.Fields(line + "\n" + string(rest))
	for word, arch := range map[string]string{"AMD64": "amd64", "ARM64": "arm64"} {
		if slices.Contains(words, word) {
			return arch, nil
		}
	}
	if slices.Contains(words, "x86") {
		return "", &NotReadyError{Reason: "devtools does not run on Windows x86"}
	}
	return "", errNotWindows
}

// sendWindows stores the executable. Windows has tar since its SSH server.
func (c *Client) sendWindows(ctx context.Context, folder, directory string, image []byte) error {
	name := "new." + newMark() + ".exe"
	// It exists already after an earlier attempt. tar tells when it is missing.
	_, _ = c.finish(ctx, "mkdir "+directory, nil)
	if reason, err := c.finish(ctx, "tar -xzf - -C "+folder, archived(name, image)); err != nil || reason != "" {
		if err == nil {
			err = &NotReadyError{Reason: "devtools could not be stored there: " + reason}
		}
		return err
	}
	reason, err := c.finish(ctx, directory+`\`+name+" __remote install "+c.Build.stamp(), nil)
	if err == nil && reason != "" {
		err = &NotReadyError{Reason: "the devtools that was sent cannot run there: " + reason}
	}
	return err
}

// finish runs a command line on the host until it ends. It returns why the
// command failed, "" when it did not.
func (c *Client) finish(ctx context.Context, line string, input []byte) (string, error) {
	program, first := c.program()
	s := &Session{command: exec.Command(program, append(first, c.arguments(line)...)...), errors: &tail{}, ended: make(chan struct{})}
	if err := s.begin(); err != nil {
		return "", err
	}
	defer context.AfterFunc(ctx, s.kill)()
	// The exit status tells whether all of it was taken.
	_, _ = s.in.Write(input)
	_ = s.in.Close()
	_, _ = io.Copy(io.Discard, s.out)
	<-s.ended
	defer s.end()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if s.err == nil {
		return "", nil
	}
	if err := s.refused(); !unfollowed(err) {
		return "", err
	}
	if said := s.errors.said(); said != "" {
		return said, nil
	}
	return s.err.Error(), nil
}

// said returns all lines as one. It leaves out where PowerShell was in a script.
func (t *tail) said() string {
	lines := []string{}
	for line := range strings.Lines(t.text()) {
		line = printable(line)
		if strings.HasPrefix(line, "+") {
			// The line before it has the number of this one.
			lines = lines[:max(0, len(lines)-1)]
			break
		}
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, " ")
}

// archived packs an executable for tar.
func archived(name string, image []byte) []byte {
	var all bytes.Buffer
	z, _ := gzip.NewWriterLevel(&all, gzip.BestSpeed)
	files := tar.NewWriter(z)
	// A buffer accepts every write.
	_ = files.WriteHeader(&tar.Header{Name: name, Mode: 0700, Size: int64(len(image)), Typeflag: tar.TypeReg})
	_, _ = files.Write(image)
	_, _ = files.Close(), z.Close()
	return all.Bytes()
}
