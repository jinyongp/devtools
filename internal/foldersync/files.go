package foldersync

import "crypto/sha256"

// Files are the files of a folder after an exchange, as one side read or wrote
// them. Both sides then have the same content.
type Files struct {
	// lists are searched in order.
	lists []records
	// written are those that the exchange put in place.
	written records
	// other are paths whose content differs from those records.
	other paths
}

// Written reports whether the exchange wrote the file on this side.
func (f Files) Written(path string) bool {
	_, written := f.written.find(path)
	return written
}

// Stamp returns the stamp that a file had with the exchanged content. It is not
// settled when the file changed so shortly before that an equal stamp later
// does not prove the same content.
func (f Files) Stamp(path string) (stamp Stamp, settled, found bool) {
	if f.other[path] {
		return Stamp{}, false, false
	}
	for _, list := range f.lists {
		if r, known := list.find(path); known {
			return r.stamp, !r.unsettled, r.Kind == File && r.stamp != (Stamp{})
		}
	}
	return Stamp{}, false, false
}

// Digest returns the SHA-256 digest of a file whose content both sides have.
func (f Files) Digest(path string) (digest [sha256.Size]byte, found bool) {
	if f.other[path] {
		return digest, false
	}
	for _, list := range f.lists {
		if r, known := list.find(path); known {
			return r.Digest, r.Kind == File
		}
	}
	return digest, false
}
