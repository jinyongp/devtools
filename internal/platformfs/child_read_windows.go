package platformfs

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// OpenChildDirectory pins a private child of the checked NTFS directory.
func (r *Root) OpenChildDirectory(name string) (*Root, error) {
	path, err := r.directChild(name)
	if err != nil {
		return nil, err
	}
	parent := r.guard.handles[len(r.guard.handles)-1]
	handle, err := openRelativeMetadataAccess(parent, name, true, windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL)
	if err != nil {
		return nil, fsError("open_directory", path, "", err)
	}
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(handle, &info); err == nil {
		if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			err = securityError(true, "reparse_or_non_directory", ErrUnsafe)
		} else {
			err = checkPrivate(handle, true)
		}
	}
	if err != nil {
		_ = windows.CloseHandle(handle)
		return nil, err
	}
	return &Root{path: path, guard: &directoryGuard{handles: []windows.Handle{handle}}}, nil
}

// OpenChildRead returns the checked file handle itself, including across an
// atomic replacement of the directory entry.
func (r *Root) OpenChildRead(name string) (*os.File, error) {
	path, err := r.directChild(name)
	if err != nil {
		return nil, err
	}
	parent := r.guard.handles[len(r.guard.handles)-1]
	return retryPrivateRead(func() (*os.File, error) {
		handle, err := openRelativeMetadataAccess(parent, name, false, windows.GENERIC_READ|windows.READ_CONTROL|windows.SYNCHRONIZE)
		if err != nil {
			return nil, fsError("open_file", path, "", err)
		}
		file := os.NewFile(uintptr(handle), path)
		if err := CheckFile(file); err != nil {
			_ = file.Close()
			return nil, err
		}
		return file, nil
	})
}

func (r *Root) directChild(name string) (string, error) {
	if filepath.Base(name) != name || name == "." || name == ".." {
		return "", ErrUnsafe
	}
	return r.child(name)
}
