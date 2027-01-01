package gitsync

// An exchange has up to three steps. The sending side offers its changes right
// away, as if nothing had changed on the other side. That side takes them or
// answers with its own changes, which the sending side merges before it offers
// again. At the end the sending side tells which files have unstaged changes,
// and the other side puts everything in place once the files are there. Its last
// answer carries repositories that commands made there.

// step is a message of the sending side. An empty one ends the exchange.
type step struct {
	Offer  *offer
	Finish *finish
	// Adopted are the made repositories that are here now.
	Adopted []string
}

// offer carries changes of repositories. Their packs follow in order.
type offer struct{ Repositories []request }

type request struct {
	// Root and Directory are paths in the folder. Directory is where the copy
	// keeps its Git directory.
	Root, Directory string
	// Base names the state that the change starts from, "" without one.
	Base   string
	Change change
	// Setup is sent when it differs from the last one.
	Setup *setup
	// Partial tells how to store the pack.
	Partial bool
	// Missing are objects of the base that are gone here. Whole asks for all
	// objects instead of those that are new.
	Missing []string
	Whole   bool
	Pack    bool
}

// reply answers an offer.
type reply struct {
	// Missing tells why there is no usable Git.
	Missing string
	Failure string
	// Waiting is sent first when another exchange of the folder is running.
	Waiting bool
	// Answers are in the order of the offer. Their packs follow in order.
	Answers []answer
}

type answer struct {
	// Taken reports that the offer starts from the state there.
	Taken bool
	// Absent reports that there is no copy.
	Absent bool
	// Base and Staged are the common state when the offer names another one.
	Base   *state
	Staged []indexEntry
	// Change is what changed there since.
	Change change
	Pack   bool
	// Large names the large files behind the pack, which follow it.
	Large []string
	// Shallow lists commits whose parents are missing there.
	Shallow []byte
}

// finish starts putting the offers in place.
type finish struct {
	// Dirty lists tracked files with unstaged changes for each repository.
	Dirty map[string][]string
	// Roots are all repositories of the folder.
	Roots []string
	// Large lists large files for each repository. Those without a path follow,
	// in the order of the roots.
	Large map[string][]large
}

// finished answers finish.
type finished struct {
	Failure string
	// Names are the states there now.
	Names map[string]string
	// Moved are repositories that a command changed in the meantime. Incomplete
	// are those of them that lack objects instead.
	Moved, Incomplete []string
	// Left are references that the other file system cannot hold.
	Left map[string][]string
	// Made are repositories that only exist there. Their packs and large files
	// follow in order. Stay lists others that cannot be brought here.
	Made []made
	Stay []string
}
