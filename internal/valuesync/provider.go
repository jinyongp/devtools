package valuesync

import "context"

// Provider talks to one external service. It only checks the sign-in, lists
// projects and reads, writes and deletes values. Comparing, deciding, storing
// and running commands stay the same for every provider.
type Provider interface {
	// Name is the stable name used in commands, output and stored links.
	Name() string
	// CheckSignIn fails when the host needs a new sign-in.
	CheckSignIn(ctx context.Context, host string) error
	Projects(ctx context.Context, host string) ([]Project, error)
	// Read returns the current shared values. It must fail rather than return
	// an earlier copy, because an old value would look like a remote change.
	Read(ctx context.Context, remote Remote) (map[string]RemoteValue, error)
	// Write creates and updates values. After an error the caller reads again
	// to learn which values arrived.
	Write(ctx context.Context, remote Remote, create, update map[string]string) error
	Delete(ctx context.Context, remote Remote, keys []string) error
}

// Project is a place the signed-in account can link to.
type Project struct {
	ID   string
	Slug string
	Name string
	Envs []string
}

// RemoteValue is one value as the provider returns it.
type RemoteValue struct {
	Text      string
	Hidden    bool // the account may not read the value
	Reference bool // the provider stores a reference and Text is its result
	Imported  bool // the value belongs to another folder or environment
}
