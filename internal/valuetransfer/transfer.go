// Package valuetransfer copies values between the vault and a provider. It
// joins the value store, the provider and the decisions of valuesync, and
// knows no command and no particular provider.
package valuetransfer

import (
	"context"
	"errors"
	"maps"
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
func connect(ctx context.Context, provider valuesync.Source, links valuesync.Links, env string, place Place) (link valuesync.Link, created bool, err error) {
	defer progress.Begin(ctx, "Checking "+provider.Title()+" sign-in")()
	if existing := links.Find(provider.Name(), env); existing != nil {
		if !place.matches(existing.Remote) {
			return link, false, &LinkError{Reason: LinkConflict, Remote: &existing.Remote}
		}
		if _, err = provider.SignIn(ctx, existing.Remote.Host); err != nil {
			err = &RemoteError{Remote: existing.Remote, Err: err}
		}
		return *existing, false, err
	}
	host, err := provider.SignIn(ctx, place.Host)
	if err != nil {
		return link, false, err
	}
	remote, err := choose(ctx, provider, host, place)
	return valuesync.Link{Provider: provider.Name(), Env: env, Remote: remote}, true, err
}

func (p Place) matches(remote valuesync.Remote) bool {
	return (p.Host == "" || p.Host == remote.Host) &&
		(p.Project == "" || p.Project == remote.ProjectID || p.Project == remote.Project) &&
		(p.Env == "" || p.Env == remote.Env) &&
		(p.Path == "" || p.Path == remote.Path)
}

// choose finds the named place among those the account can use.
func choose(ctx context.Context, provider valuesync.Source, host string, place Place) (valuesync.Remote, error) {
	projects, err := provider.Projects(ctx, host)
	if err != nil {
		return valuesync.Remote{}, err
	}
	if len(projects) == 0 {
		return valuesync.Remote{}, &LinkError{Reason: NoProjects}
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
		return valuesync.Remote{}, missing
	}
	project, path := projects[at], place.Path
	if path == "" {
		path = "/"
	}
	return valuesync.Remote{Host: host, ProjectID: project.ID, Project: project.Slug, Name: project.Name, Env: place.Env, Path: path}, nil
}

// errSuperseded means that another command transferred values through the same
// link while this one read the provider. The records are then newer than what
// was read, and an old remote value would look like a remote change.
var errSuperseded = errors.New("superseded by another transfer")

// current returns the link to update. Another command may have changed it
// while the provider was asked, and values must not go to the wrong record.
func current(links *valuesync.Links, used valuesync.Link, created bool) (*valuesync.Link, error) {
	found := links.Find(used.Provider, used.Env)
	switch {
	case found != nil && found.Remote != used.Remote:
		return nil, &LinkError{Reason: LinkConflict, Remote: &found.Remote}
	case found != nil && (created || !maps.Equal(found.Records, used.Records)):
		return nil, errSuperseded
	case found != nil:
		return found, nil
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
