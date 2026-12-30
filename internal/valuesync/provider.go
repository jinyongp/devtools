package valuesync

import "context"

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

// Provider is a source that also accepts changes.
type Provider interface {
	Source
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
	NotFoundOrDenied  = "not_found_or_denied"
	Offline           = "offline"
	Timeout           = "timeout"
	RateLimited       = "rate_limited"
	ServerError       = "server_error"
	InvalidResponse   = "invalid_response"
	CommandNotFound   = "not_found"
	VersionMismatched = "version_mismatch"
)
