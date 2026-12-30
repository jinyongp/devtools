package valuesync

import (
	"context"
	"errors"
	"io"
	"time"
)

// Source reads from one external service. Comparing, deciding, storing and
// running commands stay the same for every provider. Its errors are *Failure
// values, or the context's error after a cancellation.
type Source interface {
	// Name is the stable name used in commands, output and stored links.
	Name() string
	// Title is the name used in sentences.
	Title() string
	// SignIn confirms a usable sign-in for host. An empty host selects the
	// current sign-in, and the returned host is the one it belongs to.
	SignIn(ctx context.Context, host string) (string, error)
	Projects(ctx context.Context, host string) ([]Project, error)
	// Read returns the current shared values. It must fail rather than return
	// an earlier copy, because an old value would look like a remote change.
	// Origins also finds out which values are references or imports.
	Read(ctx context.Context, remote Remote, origins bool) (map[string]RemoteValue, error)
}

// Provider is a source that also accepts changes. One call changes at most
// MaxBatch keys. After an error the caller reads again to learn which of them
// changed.
type Provider interface {
	Source
	// Unsupported explains why the service would not keep value as it is.
	Unsupported(value string) Reason
	// Create fails with ErrMoved, changing nothing, when a key already exists.
	Create(ctx context.Context, remote Remote, values map[string]string) error
	// Update fails with ErrMoved, changing nothing, when a key does not exist.
	Update(ctx context.Context, remote Remote, values map[string]string) error
	// Delete fails with ErrMoved when a key does not exist.
	Delete(ctx context.Context, remote Remote, keys []string) error
	// NewProject is the external command that creates a project.
	NewProject(name string) []string
	// CreateProject creates one with its default environments. It fails with
	// NotCreated when the service refused it.
	CreateProject(ctx context.Context, host, name string) (Project, error)
	// Login lets the person at this terminal sign in to host, or to the server
	// they choose when host is empty.
	Login(ctx context.Context, host string, in io.Reader, out io.Writer) error
}

const MaxBatch = 20

// ErrMoved reports that somebody added or removed a key since the last read.
var ErrMoved = errors.New("a key was added or removed at the provider")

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
	Reference bool // the provider stores a reference and Text is its result; needs origins
	Imported  bool // the value belongs to another folder or environment; needs origins
}

// Failure is a provider problem in terms that every command understands.
type Failure struct {
	Code     string
	Reason   string
	Program  string   // the external command
	Observed string   // the version found, for an outdated CLI
	Required string   // the version needed, for a missing or outdated CLI
	Fix      []string // the external command that resolves it, if there is one
	Help     string   // where to read more when no command fits
	// RetryAfter is how long the service refuses requests, when it limits them
	// for a short time only.
	RetryAfter time.Duration
}

func (f *Failure) Error() string { return f.Code + ": " + f.Reason }

const (
	CLIMissing    = "provider_cli_missing"
	CLIOutdated   = "provider_cli_outdated"
	LoginRequired = "provider_login_required"
	AccessDenied  = "provider_access_denied"
	Unavailable   = "provider_unavailable"

	SignedOut         = "signed_out"
	SessionExpired    = "session_expired"
	LoginNotCompleted = "login_not_completed"
	NotFoundOrDenied  = "not_found_or_denied"
	WriteDenied       = "write_denied"
	Offline           = "offline"
	Timeout           = "timeout"
	RateLimited       = "rate_limited"
	ServerError       = "server_error"
	InvalidResponse   = "invalid_response"
	CommandNotFound   = "not_found"
	NotCreated        = "project_not_created"
	VersionMismatched = "version_mismatch"
)
