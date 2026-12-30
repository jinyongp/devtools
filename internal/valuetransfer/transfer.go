// Package valuetransfer copies values between the vault and a provider. It
// joins the value store, the provider and the decisions of valuesync, and
// knows no command and no particular provider.
package valuetransfer

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/valuesync"
)

// Store is the vault side.
type Store interface {
	ReadSync(ctx context.Context, env string) (values.SyncState, *protocol.Error)
	UpdateSync(ctx context.Context, env string, change func(*values.SyncState, *values.Editor) *protocol.Error) (bool, *protocol.Error)
	// DiscardLinks removes a links record that cannot be read.
	DiscardLinks(ctx context.Context) (bool, *protocol.Error)
	// LockSync keeps a second transfer of the same profile waiting.
	LockSync(ctx context.Context) (release func(), failure *protocol.Error)
}

// Place names the remote to link to. Empty fields were not given.
type Place struct {
	Host    string
	Project string // slug or ID
	Env     string
	Path    string
}

// Item reports one compared key. State is its state before the command.
type Item struct {
	Key    string           `json:"key"`
	Kind   values.Kind      `json:"kind"`
	State  valuesync.State  `json:"state"`
	Action valuesync.Action `json:"action"`
	Reason valuesync.Reason `json:"reason,omitempty"`
	record valuesync.Record
}

// Result describes a finished transfer or its preview.
type Result struct {
	Remote      valuesync.Remote
	LinkCreated bool
	Applicable  bool
	Changed     bool
	Items       []Item
}

const (
	LinkMissing  = "link_missing"
	LinkConflict = "link_conflict"
	NoProjects   = "no_projects"
)

// LinkError reports that the environment has no usable link.
type LinkError struct {
	Reason  string
	Remote  *valuesync.Remote   // the existing link, for a conflict
	Choices []valuesync.Project // what the account can link to
	Missing []string            // the fields of Place that are needed
}

func (e *LinkError) Error() string { return "link: " + e.Reason }

// RemoteError is a provider failure at a known remote.
type RemoteError struct {
	Remote valuesync.Remote
	Linked bool // the link is saved
	Err    error
}

func (e *RemoteError) Error() string { return e.Err.Error() }
func (e *RemoteError) Unwrap() error { return e.Err }

// BlockedError names the keys that stopped the whole command. Nothing changed.
type BlockedError struct {
	Remote valuesync.Remote
	Items  []Item
}

func (e *BlockedError) Error() string { return "blocked keys" }

// connect confirms the sign-in and returns the link of env. A new link is not
// saved here; it becomes permanent together with the first transfer.
func connect(ctx context.Context, provider valuesync.Source, guide Guide, links valuesync.Links, env string, place Place) (link valuesync.Link, created bool, err error) {
	defer progress.Begin(ctx, "Checking "+provider.Title()+" sign-in")()
	if existing := links.Find(provider.Name(), env); existing != nil {
		if !place.matches(existing.Remote) {
			return link, false, &LinkError{Reason: LinkConflict, Remote: &existing.Remote}
		}
		if _, err = signIn(ctx, provider, guide, existing.Remote.Host); err != nil {
			err = &RemoteError{Remote: existing.Remote, Linked: true, Err: err}
		}
		return *existing, false, err
	}
	host, err := signIn(ctx, provider, guide, place.Host)
	if err != nil {
		return link, false, err
	}
	remote, err := choose(ctx, provider, guide, host, place)
	return valuesync.Link{Provider: provider.Name(), Env: env, Remote: remote}, true, err
}

func (p Place) matches(remote valuesync.Remote) bool {
	return (p.Host == "" || p.Host == remote.Host) &&
		(p.Project == "" || p.Project == remote.ProjectID || p.Project == remote.Project) &&
		(p.Env == "" || p.Env == remote.Env) &&
		(p.Path == "" || p.Path == remote.Path)
}

// choose finds the named place among those the account can use.
func choose(ctx context.Context, provider valuesync.Source, guide Guide, host string, place Place) (valuesync.Remote, error) {
	projects, err := patiently(ctx, provider.Title(), func() ([]valuesync.Project, error) { return provider.Projects(ctx, host) })
	if err != nil {
		return valuesync.Remote{}, err
	}
	project, err := place.find(projects)
	var missing *LinkError
	if guide != nil && errors.As(err, &missing) && (missing.Reason == LinkMissing || missing.Reason == NoProjects && place.Project == "") {
		project, place.Env, err = guide.Choose(ctx, host, missing.Choices, place)
	}
	if err != nil {
		return valuesync.Remote{}, err
	}
	path := place.Path
	if path == "" {
		path = "/"
	}
	return valuesync.Remote{Host: host, ProjectID: project.ID, Project: project.Slug, Name: project.Name, Env: place.Env, Path: path}, nil
}

// find returns the project of a complete place. Otherwise the error names what
// is missing and the projects that fit the rest.
func (place Place) find(projects []valuesync.Project) (valuesync.Project, error) {
	if len(projects) == 0 {
		return valuesync.Project{}, &LinkError{Reason: NoProjects}
	}
	missing := &LinkError{Reason: LinkMissing, Choices: projects}
	if place.Project == "" {
		missing.Missing = append(missing.Missing, "project")
	}
	if place.Env == "" {
		missing.Missing = append(missing.Missing, "env")
	}
	at := slices.IndexFunc(projects, func(p valuesync.Project) bool { return p.ID == place.Project || p.Slug == place.Project })
	if place.Project != "" && at < 0 || at >= 0 && place.Env != "" && !slices.Contains(projects[at].Envs, place.Env) {
		missing.Reason = valuesync.NotFoundOrDenied
	}
	if at >= 0 {
		missing.Choices = projects[at : at+1]
	}
	if len(missing.Missing) > 0 || missing.Reason != LinkMissing {
		return valuesync.Project{}, missing
	}
	return projects[at], nil
}

// begin returns the values and links of env. The vault comes first: a locked
// one stops here, before the network and before waiting for another transfer.
// Records must not change between reading the provider and saving, or an older
// remote value would look like a remote change.
func begin(ctx context.Context, store Store, env string, preview bool) (state values.SyncState, release func(), err error) {
	state, failure := store.ReadSync(ctx, env)
	if failure != nil {
		return state, nil, failure
	}
	if preview {
		return state, func() {}, nil
	}
	if release, failure = store.LockSync(ctx); failure != nil {
		return state, nil, failure
	}
	if state, failure = store.ReadSync(ctx, env); failure != nil {
		release()
		return state, nil, failure
	}
	return state, release, nil
}

// current returns the link to update. Another command may have changed it
// while the provider was asked, and values must not go to the wrong record.
func current(links *valuesync.Links, used valuesync.Link, created bool) (*valuesync.Link, error) {
	found := links.Find(used.Provider, used.Env)
	switch {
	case found != nil && found.Remote == used.Remote:
		return found, nil
	case found != nil:
		return nil, &LinkError{Reason: LinkConflict, Remote: &found.Remote}
	case !created:
		return nil, &LinkError{Reason: LinkMissing}
	}
	*links = append(*links, used)
	return &(*links)[len(*links)-1], nil
}

// record saves what both sides now hold.
func record(link *valuesync.Link, items []Item, synced func(key string) string) {
	if link.Records == nil {
		link.Records = map[string]valuesync.Fingerprint{}
	}
	for _, item := range items {
		switch item.record {
		case valuesync.SaveRecord:
			link.Records[item.Key] = valuesync.FingerprintOf(synced(item.Key))
		case valuesync.DropRecord:
			delete(link.Records, item.Key)
		}
	}
	link.LastSyncedAt = time.Now().UTC().Unix()
}

func blockedItems(items []Item) (blocked []Item) {
	for _, item := range items {
		if item.Action == valuesync.Stop || item.Action == valuesync.Reject {
			blocked = append(blocked, item)
		}
	}
	return blocked
}
