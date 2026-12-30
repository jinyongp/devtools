// Package infisical runs the official infisical command. That command owns the
// sign-in; devtools never sees or stores its credentials.
package infisical

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/vault"
	"github.com/jinyongp/devtools/internal/versionrange"
)

const (
	// MinimumVersion is the version every used command was checked with.
	MinimumVersion = "0.46.4"
	DefaultHost    = "https://app.infisical.com"
	program        = "infisical"
	installHelp    = "https://infisical.com/docs/cli/install"

	interruptedCode = 130 // Ctrl-C ended the command
)

// CLI is the provider. Its zero value finds infisical on PATH.
type CLI struct {
	limit time.Duration
	run   func(context.Context, request) (result, error)
}

// request is one call. Values are passed as KEY=@path, where the path is a
// pipe, so they appear neither in the arguments nor in a file.
type request struct {
	args   []string
	values map[string]string
}

type result struct {
	code        int
	out, notice []byte
}

func (CLI) Name() string  { return "infisical" }
func (CLI) Title() string { return "Infisical" }

func locate() (string, error) {
	path, err := exec.LookPath(program)
	if err != nil {
		return "", &valuesync.Failure{Code: valuesync.CLIMissing, Reason: valuesync.CommandNotFound, Program: program, Required: MinimumVersion, Fix: installCommand(), Help: installHelp}
	}
	return filepath.Abs(path)
}

func installCommand() []string {
	switch {
	case runtime.GOOS == "windows":
		return []string{"winget", "install", "infisical"}
	case runtime.GOOS == "darwin" || found("brew"):
		return []string{"brew", "install", "infisical/get-cli/infisical"}
	case found("npm"):
		return []string{"npm", "install", "-g", "@infisical/cli"}
	}
	return nil
}

func updateCommand(path string) []string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	switch path = filepath.ToSlash(path); {
	case strings.Contains(path, "/node_modules/"):
		return []string{"npm", "install", "-g", "@infisical/cli@latest"}
	case strings.Contains(path, "/Cellar/"):
		return []string{"brew", "upgrade", "infisical"}
	case strings.Contains(path, "/WinGet/"):
		return []string{"winget", "upgrade", "infisical"}
	}
	return nil
}

func found(name string) bool { _, err := exec.LookPath(name); return err == nil }

// environment drops the token variable: it would silently replace the sign-in
// and a service token ignores the selected project. It also drops the task
// credentials, as for every other program.
func environment() []string {
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains([]string{"INFISICAL_TOKEN", "INFISICAL_DISABLE_UPDATE_CHECK", "DEVTOOLS_TASK_CONTEXT"}, strings.ToUpper(name))
	})
	return append(env, "INFISICAL_DISABLE_UPDATE_CHECK=1")
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
	full  bool
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	if b.Len()+len(data) > b.limit {
		b.full = true
		return len(data), nil
	}
	return b.Buffer.Write(data)
}

// call runs one request. Its output may hold values, so callers interpret it
// and never forward it.
func (c CLI) call(ctx context.Context, args ...string) (result, error) {
	return c.send(ctx, request{args: args})
}

func (c CLI) send(ctx context.Context, r request) (result, error) {
	limit := c.limit
	if limit == 0 {
		limit = 30 * time.Second
	}
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	run := c.run
	if run == nil {
		run = execute
	}
	got, err := run(limited, r)
	if ctx.Err() != nil {
		return result{}, ctx.Err()
	}
	if limited.Err() != nil {
		return result{}, unavailable(valuesync.Timeout)
	}
	return got, err
}

func execute(ctx context.Context, r request) (result, error) {
	path, err := locate()
	if err != nil {
		return result{}, err
	}
	out, notice := &limitedBuffer{limit: vault.MaxDocumentBytes}, &limitedBuffer{limit: 1 << 20}
	keys := slices.Sorted(maps.Keys(r.values))
	inputs := make([][]byte, len(keys))
	for i, key := range keys {
		inputs[i] = []byte(r.values[key])
		defer clear(inputs[i])
	}
	code, failure := process.ExecuteWithInputs(ctx, inputs, func(paths []string) []string {
		args := append([]string{path}, r.args...)
		for i, key := range keys {
			args = append(args, key+"=@"+paths[i])
		}
		return args
	}, "", environment(), out, notice)
	if failure != nil || out.full {
		return result{}, unavailable(valuesync.InvalidResponse)
	}
	return result{code: code, out: out.Bytes(), notice: notice.Bytes()}, nil
}

func unavailable(reason string) error {
	return &valuesync.Failure{Code: valuesync.Unavailable, Reason: reason, Program: program}
}

func accessDenied() error {
	return &valuesync.Failure{Code: valuesync.AccessDenied, Reason: valuesync.NotFoundOrDenied, Program: program, Fix: []string{program, "login", "status"}}
}

func loginRequired(reason, host string) *valuesync.Failure {
	fix := []string{program, "login"}
	if host != "" && host != DefaultHost {
		fix = append(fix, "--domain", host)
	}
	return &valuesync.Failure{Code: valuesync.LoginRequired, Reason: reason, Program: program, Fix: fix}
}

var versionOutput = regexp.MustCompile(`\bv?(\d+\.\d+\.\d+)\b`)

func (c CLI) checkVersion(ctx context.Context) error {
	got, err := c.call(ctx, "--version")
	if err != nil {
		return err
	}
	observed := ""
	if match := versionOutput.FindSubmatch(got.out); match != nil {
		observed = string(match[1])
	}
	supported, err := versionrange.Parse(">=" + MinimumVersion)
	if err != nil {
		return err
	}
	if got.code == 0 && supported.Match(observed) {
		return nil
	}
	path, err := locate()
	if err != nil && c.run == nil {
		return err
	}
	return &valuesync.Failure{Code: valuesync.CLIOutdated, Reason: valuesync.VersionMismatched, Program: program, Observed: observed, Required: MinimumVersion, Fix: updateCommand(path), Help: installHelp}
}

// SignIn must run before any other request: without a session, reading values
// makes the infisical command start its own interactive sign-in.
func (c CLI) SignIn(ctx context.Context, host string) (string, error) {
	version := make(chan error, 1)
	go func() { version <- c.checkVersion(ctx) }()
	args := []string{"login", "status", "--json"}
	if host != "" {
		args = append(args, "--domain", host)
	}
	got, err := c.call(ctx, args...)
	if old := <-version; old != nil {
		return "", old
	}
	if err != nil {
		return "", err
	}
	var status struct {
		Sessions []struct {
			Status string `json:"status"`
			Domain string `json:"domain"`
		} `json:"sessions"`
	}
	// A session for another host fails without JSON.
	if json.Unmarshal(got.out, &status) != nil || len(status.Sessions) == 0 {
		return "", loginRequired(valuesync.SignedOut, host)
	}
	session := status.Sessions[0]
	if session.Status != "authenticated" {
		return "", loginRequired(valuesync.SessionExpired, firstText(host, session.Domain))
	}
	if host = firstText(host, session.Domain); host == "" {
		return "", unavailable(valuesync.InvalidResponse)
	}
	return host, nil
}

// Login runs the infisical sign-in, which has its own questions and output.
func (CLI) Login(ctx context.Context, host string, in io.Reader, out io.Writer) error {
	path, err := locate()
	if err != nil {
		return err
	}
	incomplete := loginRequired(valuesync.LoginNotCompleted, host)
	argv := append([]string{path}, incomplete.Fix[1:]...)
	code, failure := process.ExecuteOwned(ctx, argv, "", environment(), in, out, out, nil)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case failure != nil:
		return failure
	case code == interruptedCode:
		return context.Canceled
	case code != 0:
		return incomplete
	}
	return nil
}

func firstText(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func (c CLI) Projects(ctx context.Context, host string) ([]valuesync.Project, error) {
	got, err := c.call(ctx, "secrets-manager", "projects", "get", "-o", "json", "--domain", host, "--silent")
	if err != nil {
		return nil, err
	}
	if err = requestFailure(got, host); err != nil {
		return nil, err
	}
	var listed []project
	if json.Unmarshal(got.out, &listed) != nil {
		return nil, unavailable(valuesync.InvalidResponse)
	}
	projects := []valuesync.Project{}
	for _, item := range listed {
		found, err := item.public()
		if err != nil {
			return nil, err
		}
		projects = append(projects, found)
	}
	return projects, nil
}

type project struct {
	ID, Name, Slug string
	Environments   []struct{ Slug string }
}

func (p project) public() (valuesync.Project, error) {
	if p.ID == "" || p.Slug == "" {
		return valuesync.Project{}, unavailable(valuesync.InvalidResponse)
	}
	result := valuesync.Project{ID: p.ID, Slug: p.Slug, Name: firstText(p.Name, p.Slug), Envs: []string{}}
	for _, env := range p.Environments {
		result.Envs = append(result.Envs, env.Slug)
	}
	return result, nil
}

func location(remote valuesync.Remote) []string {
	return []string{"--projectId", remote.ProjectID, "--env", remote.Env, "--path", remote.Path, "--domain", remote.Host, "--silent"}
}

type exported struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Type   string `json:"type"`
	Hidden bool   `json:"secretValueHidden"`
}

// export reads values. Personal overrides belong to one user, so only shared
// values count.
func (c CLI) export(ctx context.Context, remote valuesync.Remote, options ...string) (map[string]exported, error) {
	args := append([]string{"secrets-manager", "secrets", "export", "--format=json", "--secret-overriding=false"}, options...)
	got, err := c.call(ctx, append(args, location(remote)...)...)
	defer clear(got.out)
	if err != nil {
		return nil, err
	}
	if err = requestFailure(got, remote.Host); err != nil {
		return nil, err
	}
	var items []exported
	if json.Unmarshal(got.out, &items) != nil {
		return nil, unavailable(valuesync.InvalidResponse)
	}
	values := map[string]exported{}
	for _, item := range items {
		if item.Type != "" && item.Type != "shared" {
			continue
		}
		if _, twice := values[item.Key]; twice || item.Key == "" {
			return nil, unavailable(valuesync.InvalidResponse)
		}
		values[item.Key] = item
	}
	return values, nil
}

func (c CLI) Read(ctx context.Context, remote valuesync.Remote, origins bool) (map[string]valuesync.RemoteValue, error) {
	type answer struct {
		values map[string]exported
		err    error
	}
	stored := make(chan answer, 1)
	if origins {
		go func() {
			values, err := c.export(ctx, remote, "--expand=false", "--include-imports=false")
			stored <- answer{values, err}
		}()
	} else {
		stored <- answer{}
	}
	resolved, err := c.export(ctx, remote)
	own := <-stored
	if err = errors.Join(err, own.err); err != nil {
		return nil, first(err)
	}
	values := map[string]valuesync.RemoteValue{}
	for key, item := range resolved {
		value := valuesync.RemoteValue{Text: item.Value, Hidden: item.Hidden}
		if value.Hidden {
			value.Text = ""
		}
		if origins {
			raw, mine := own.values[key]
			value.Imported = !mine
			value.Reference = mine && raw.Value != item.Value
		}
		values[key] = value
	}
	return values, nil
}

// first returns one *Failure of a joined error, so callers see a single cause.
func first(err error) error {
	var failure *valuesync.Failure
	if errors.As(err, &failure) {
		return failure
	}
	return err
}

// responseCode matches the three ways the command writes the server's answer.
var responseCode = regexp.MustCompile(`(?:Response Code: |\[status-code=|"statusCode": ?)(\d{3})`)

// requestFailure explains a failed request. The command reports most failures
// as text. It also succeeds with earlier values while offline and only warns
// on stderr, so any notice makes the result unusable.
func requestFailure(got result, host string) error {
	if got.code == 0 {
		if len(bytes.TrimSpace(got.notice)) > 0 {
			return unavailable(valuesync.Offline)
		}
		return nil
	}
	if match := responseCode.FindSubmatch(got.notice); match != nil {
		switch code := string(match[1]); {
		case code == "401":
			return loginRequired(valuesync.SessionExpired, host)
		case code == "403" || code == "404":
			return accessDenied()
		case code == "429":
			return &valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.RateLimited, Program: program, RetryAfter: retryAfter(got.notice)}
		case code[0] == '5':
			return unavailable(valuesync.ServerError)
		}
		return unavailable(valuesync.InvalidResponse)
	}
	switch {
	case bytes.Contains(got.notice, []byte(`"auth_required"`)):
		return loginRequired(valuesync.SignedOut, host)
	case bytes.Contains(got.notice, []byte(`"permission_denied"`)) || bytes.Contains(got.notice, []byte(`"project_not_found"`)):
		return accessDenied()
	case bytes.Contains(got.notice, []byte("Unable to complete api request")):
		return unavailable(valuesync.Offline)
	}
	return unavailable(valuesync.InvalidResponse)
}

// limitWindow is the period in which Infisical Cloud counts requests.
const limitWindow = time.Minute

var retryNotice = regexp.MustCompile(`try again in (\d+) seconds?`)

// retryAfter reads how long the server refuses requests. A longer time than
// its window has another cause, which waiting would only hide.
func retryAfter(notice []byte) time.Duration {
	match := retryNotice.FindSubmatch(notice)
	if match == nil {
		return limitWindow
	}
	wait, err := time.ParseDuration(string(match[1]) + "s")
	if err != nil || wait > limitWindow {
		return 0
	}
	return max(wait, time.Second)
}

// referencePattern matches what the server replaces when a value is read.
var referencePattern = regexp.MustCompile(`\$\{[^}]*\}`)

// Unsupported follows what the server was seen to do: it removes whitespace
// around a value, except for one final line break, and reports success.
func (CLI) Unsupported(value string) valuesync.Reason {
	trimmed := strings.TrimFunc(value, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' })
	switch {
	case trimmed == "":
		return valuesync.EmptyValue
	case trimmed != strings.TrimSuffix(value, "\n"):
		return valuesync.OuterWhitespace
	case referencePattern.MatchString(value):
		return valuesync.Reference
	}
	return ""
}

func (CLI) NewProject(name string) []string {
	return []string{program, "secrets-manager", "projects", "create", "--name", name}
}

func (c CLI) CreateProject(ctx context.Context, host, name string) (valuesync.Project, error) {
	got, err := c.call(ctx, append(c.NewProject(name)[1:], "-o", "json", "--domain", host, "--silent")...)
	if err != nil {
		return valuesync.Project{}, err
	}
	if got.code != 0 {
		var failed *valuesync.Failure
		if err = requestFailure(got, host); errors.As(err, &failed) && (failed.Code == valuesync.AccessDenied || failed.Reason == valuesync.InvalidResponse) {
			failed.Reason = valuesync.NotCreated
		}
		return valuesync.Project{}, err
	}
	var created project
	if json.Unmarshal(got.out, &created) != nil {
		return valuesync.Project{}, unavailable(valuesync.InvalidResponse)
	}
	return created.public()
}

func (c CLI) Create(ctx context.Context, remote valuesync.Remote, values map[string]string) error {
	return c.change(ctx, remote, values, "create")
}

func (c CLI) Update(ctx context.Context, remote valuesync.Remote, values map[string]string) error {
	return c.change(ctx, remote, values, "update")
}

func (c CLI) Delete(ctx context.Context, remote valuesync.Remote, keys []string) error {
	return c.change(ctx, remote, nil, append([]string{"delete", "--yes"}, keys...)...)
}

// change runs a command that writes. JSON output is needed to recognize an
// error, but it also repeats the values, so nothing of it is kept.
func (c CLI) change(ctx context.Context, remote valuesync.Remote, values map[string]string, action ...string) error {
	args := slices.Concat([]string{"secrets-manager", "secrets"}, action, []string{"--type=shared", "-o", "json"}, location(remote))
	got, err := c.send(ctx, request{args: args, values: values})
	clear(got.out)
	if err != nil || got.code == 0 {
		return err
	}
	code := responseCode.FindSubmatch(got.notice)
	if action[0] == "delete" && code != nil && string(code[1]) == "404" || bytes.Contains(got.notice, []byte(`"secret_exists"`)) || bytes.Contains(got.notice, []byte(`"secret_not_found"`)) {
		return valuesync.ErrMoved
	}
	err = requestFailure(got, remote.Host)
	var failure *valuesync.Failure
	if errors.As(err, &failure) && failure.Code == valuesync.AccessDenied {
		failure.Reason = valuesync.WriteDenied
	}
	return err
}
