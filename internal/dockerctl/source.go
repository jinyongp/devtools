package dockerctl

import (
	"archive/tar"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// ephemeral are the editor temporary files Compose Watch never syncs
// (compose pkg/watch/ephemeral.go), so the initial copy leaves them out too.
var ephemeral = []string{
	"**/*___jb_old___", "**/*___jb_tmp___", "**/.idea/**",
	"**/.#*", "**/#*#",
	"**/4913", "**/*~", "**/.*.swp", "**/.*.swx", "**/.*.swo", "**/.*.swn",
	"**/.*.kate-swp",
	"**/*-go-tmp-umask",
}

type pattern struct {
	re      *regexp.Regexp
	exclude bool
}

// matcher follows the .dockerignore rules Compose Watch applies to
// develop.watch.ignore: patterns are relative to the watched path, `**`
// spans directories, `!` re-includes, and a matching directory covers
// everything below it.
type matcher []pattern

func newMatcher(patterns []string) (matcher, error) {
	var m matcher
	for _, raw := range append(append([]string{}, ephemeral...), patterns...) {
		p := strings.TrimSpace(raw)
		exclude := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(p, "!")
		p = strings.Trim(path.Clean("/"+filepath.ToSlash(p)), "/")
		if p == "" || p == "." {
			continue
		}
		re, err := compile(p)
		if err != nil {
			return nil, fmt.Errorf("ignore pattern %q: %w", raw, err)
		}
		m = append(m, pattern{re: re, exclude: exclude})
	}
	return m, nil
}

func compile(p string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '*' && i+1 < len(p) && p[i+1] == '*':
			i++
			if i+1 < len(p) && p[i+1] == '/' {
				i++
				b.WriteString("(.*/)?")
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '[':
			end := strings.IndexByte(p[i:], ']')
			if end < 0 {
				return nil, fmt.Errorf("unterminated character class")
			}
			b.WriteString(p[i : i+end+1])
			i += end
		case c == '\\' && i+1 < len(p):
			i++
			b.WriteString(regexp.QuoteMeta(string(p[i])))
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// ignored reports whether rel (slash-separated, relative to the watched
// path) or one of its parent directories matches; the last matching
// pattern decides, as in .dockerignore.
func (m matcher) ignored(rel string) bool {
	result := false
	for _, p := range m {
		hit := false
		for candidate := rel; candidate != "." && candidate != ""; candidate = path.Dir(candidate) {
			if p.re.MatchString(candidate) {
				hit = true
				break
			}
		}
		if hit {
			result = !p.exclude
		}
	}
	return result
}

func (m matcher) reincludes() bool {
	for _, p := range m {
		if p.exclude {
			return true
		}
	}
	return false
}

// writeSource streams root as a tar archive with paths relative to root,
// leaving out ignored files; a root that is a single file is archived as
// name. Links are archived as links; sockets and devices are skipped.
func writeSource(w io.Writer, root, name string, ignore []string) error {
	m, err := newMatcher(ignore)
	if err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	if info.IsDir() != (name == "") {
		return fmt.Errorf("%s changed between a file and a directory while it was copied", filepath.Base(root))
	}
	if !info.IsDir() {
		if err := addFile(tw, root, name, info); err != nil {
			return err
		}
		return tw.Close()
	}
	err = filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, file)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if m.ignored(rel) {
			// A `!` pattern may re-include something below an ignored
			// directory; only without one is the whole directory skipped.
			// Extraction creates the parents of re-included files.
			if d.IsDir() && !m.reincludes() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return addFile(tw, file, rel, info)
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

func addFile(tw *tar.Writer, file, name string, info fs.FileInfo) error {
	mode := info.Mode()
	if !mode.IsRegular() && !mode.IsDir() && mode&fs.ModeSymlink == 0 {
		return nil
	}
	link := ""
	if mode&fs.ModeSymlink != 0 {
		target, err := os.Readlink(file)
		if err != nil {
			return err
		}
		link = target
	}
	header, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	header.Name = name
	if mode.IsDir() {
		header.Name += "/"
	}
	// The engine maps ownership to the container user (copyUIDGID), as
	// Compose Watch does, so the host owner is not carried over.
	header.Uid, header.Gid, header.Uname, header.Gname = 0, 0, "", ""
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	if !mode.IsRegular() {
		return nil
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.CopyN(tw, f, header.Size); err != nil {
		return fmt.Errorf("%s changed while it was copied: %w", name, err)
	}
	return nil
}
