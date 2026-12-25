package dockerctl

import (
	"archive/tar"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/dockerspec"
)

// writeSource streams root as a tar archive with paths relative to root,
// leaving out ignored files; a root that is a single file is archived as
// name. Links are archived as links; sockets and devices are skipped. The
// entries belong to uid and gid, not to their owner on the host.
func writeSource(w io.Writer, root, name string, sync dockerspec.Sync, uid, gid int) error {
	f, err := sync.Filter()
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
		if err := addFile(tw, root, name, info, uid, gid); err != nil {
			return err
		}
		return tw.Close()
	}
	err = filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(root, file)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if rel != "." {
			if ignored, below := f.Ignored(rel); ignored {
				// Extraction creates the parents of re-included files.
				if d.IsDir() && below {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return addFile(tw, file, rel, info, uid, gid)
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

func addFile(tw *tar.Writer, file, name string, info fs.FileInfo, uid, gid int) error {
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
	header.Uid, header.Gid, header.Uname, header.Gname = uid, gid, "", ""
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
