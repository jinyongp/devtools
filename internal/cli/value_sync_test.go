package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/valuesync/infisical"
)

// syncSource stands for a provider with one project list and one set of values.
type syncSource struct {
	values        map[string]valuesync.RemoteValue
	projects      []valuesync.Project
	signIn, reads error
	// logins and creates refuse an interactive sign-in and a new project.
	logins, creates error
	// stays signed out although the sign-in command succeeds.
	stays bool
	// writes ends the request after this many keys.
	writes   error
	accepted int
	calls    int
}

func (s *syncSource) Name() string  { return "infisical" }
func (s *syncSource) Title() string { return "Infisical" }
func (s *syncSource) SignIn(_ context.Context, host string) (string, error) {
	s.calls++
	if host == "" {
		host = "https://app.infisical.com"
	}
	return host, s.signIn
}
func (s *syncSource) Projects(context.Context, string) ([]valuesync.Project, error) {
	return s.projects, nil
}
func (s *syncSource) Read(context.Context, valuesync.Remote, bool) (map[string]valuesync.RemoteValue, error) {
	return maps.Clone(s.values), s.reads
}
func (s *syncSource) Unsupported(value string) valuesync.Reason {
	return infisical.CLI{}.Unsupported(value)
}
func (s *syncSource) NewProject(name string) []string { return infisical.CLI{}.NewProject(name) }
func (s *syncSource) CreateProject(_ context.Context, _, name string) (valuesync.Project, error) {
	if s.creates != nil {
		return valuesync.Project{}, s.creates
	}
	project := valuesync.Project{ID: "id-" + name, Slug: name + "-x1", Name: name, Envs: []string{"dev", "prod"}}
	s.projects = append(s.projects, project)
	return project, nil
}
func (s *syncSource) Login(_ context.Context, _ string, in io.Reader, out io.Writer) error {
	fmt.Fprintln(out, "(infisical login)")
	if s.logins == nil && !s.stays {
		s.signIn = nil
	}
	return s.logins
}
func (s *syncSource) change(keys []string, apply func(string)) error {
	slices.Sort(keys)
	if s.writes != nil {
		keys = keys[:s.accepted]
	}
	for _, key := range keys {
		apply(key)
	}
	return s.writes
}
func (s *syncSource) Create(_ context.Context, _ valuesync.Remote, texts map[string]string) error {
	return s.change(slices.Collect(maps.Keys(texts)), func(key string) { s.values[key] = valuesync.RemoteValue{Text: texts[key]} })
}
func (s *syncSource) Update(ctx context.Context, remote valuesync.Remote, texts map[string]string) error {
	return s.Create(ctx, remote, texts)
}
func (s *syncSource) Delete(_ context.Context, _ valuesync.Remote, keys []string) error {
	return s.change(slices.Clone(keys), func(key string) { delete(s.values, key) })
}
func (s *syncSource) set(texts ...string) {
	for i := 0; i < len(texts); i += 2 {
		s.values[texts[i]] = valuesync.RemoteValue{Text: texts[i+1]}
	}
}

// syncApp is a project named demo with an unlocked vault.
func syncApp(t *testing.T) (*App, *syncSource) {
	t.Helper()
	t.Chdir(privateTempDir(t))
	if err := os.WriteFile("devtools.toml", []byte("profile = 'demo'\n[commands.web]\nexec = ['web']\nvars = ['PUBLIC_URL']\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := testApp(t)
	initializeTestVault(t, app)
	source := &syncSource{values: map[string]valuesync.RemoteValue{}, projects: []valuesync.Project{{ID: "id-1", Slug: "devtools-test-2p-dg", Name: "devtools-test", Envs: []string{"dev", "staging", "prod"}}}}
	app.valueProviders = []valuesync.Provider{source}
	return app, source
}

const canarySyncValue = "CANARY-SYNC-VALUE"

// syncText runs one command as text and checks that no value is shown.
func syncText(t *testing.T, app *App, exit int, args ...string) string {
	t.Helper()
	code, out, diagnostic := invoke(t, app, "", append([]string{"--format", "text"}, args...)...)
	// A slow computer also shows progress there, which has its own tests.
	diagnostic = strings.TrimPrefix(diagnostic, "Running devtools "+strings.Join(args[:2], " ")+"\n")
	if code != exit || (code == 0) != (diagnostic == "") || (code != 0) != (out == "") {
		t.Fatalf("%v: exit %d, stdout %q, stderr %q", args, code, out, diagnostic)
	}
	if strings.Contains(out+diagnostic, canarySyncValue) {
		t.Fatalf("%v showed a value", args)
	}
	return out + diagnostic
}

func wantScreen(t *testing.T, name, got, want string) {
	t.Helper()
	if got = strings.TrimSpace(got); got != strings.TrimSpace(want) {
		t.Errorf("%s:\n%s\n--- want ---\n%s", name, got, strings.TrimSpace(want))
	}
}

func setSecret(t *testing.T, app *App, key, value string) {
	t.Helper()
	if code, _, diagnostic := invoke(t, app, value, "secret", "set", key, "--stdin"); code != 0 {
		t.Fatal(diagnostic)
	}
}

func TestValuesPullScreens(t *testing.T) {
	app, source := syncApp(t)
	pull := []string{"values", "pull", "infisical"}
	linked := append(pull[:3:3], "--remote-project", "devtools-test-2p-dg", "--remote-env", "dev")

	wantScreen(t, "not linked", syncText(t, app, 3, pull...), `
Error: This environment is not linked to an Infisical project.

Profile      demo
Environment  common

Name           Project              Environments
devtools-test  devtools-test-2p-dg  dev, staging, prod

Next: Choose the project and environment to link, then run this command again.
Requires: remote-project, remote-env.
Next: Inspect the accepted input methods before supplying the missing input.
  devtools help values pull`)

	source.set("STRIPE_KEY", canarySyncValue, "A", canarySyncValue)
	setSecret(t, app, "PRIVATE", canarySyncValue)
	wantScreen(t, "first preview", syncText(t, app, 0, append(linked, "--dry-run")...), `
Preview: Pull from Infisical.

Profile      demo
Environment  common
Remote       devtools-test / dev

Kind    Key         State              Action
secret  A           Only in Infisical  add
secret  STRIPE_KEY  Only in Infisical  add

Not changed: 1 only in vault.

No changes were applied.

Next: Apply this pull.
  devtools values pull infisical --remote-project devtools-test-2p-dg --remote-env dev`)

	source.set("PUBLIC_URL", canarySyncValue)
	wantScreen(t, "first pull", syncText(t, app, 0, linked...), `
Pulled 3 keys from Infisical.

Profile      demo
Environment  common
Remote       devtools-test / dev (newly linked)

Kind      Key         Action
secret    A           add
variable  PUBLIC_URL  add
secret    STRIPE_KEY  add

Not changed: 1 only in vault.`)

	wantScreen(t, "nothing new", syncText(t, app, 0, "values", "pull"), `
No changes to values.

Profile      demo
Environment  common
Remote       devtools-test / dev

Not changed: 3 in sync, 1 only in vault.`)

	source.set("API_TOKEN", canarySyncValue, "STRIPE_KEY", canarySyncValue+"2", "PRIVATE", "theirs", "my-key", canarySyncValue)
	source.values["HIDDEN"] = valuesync.RemoteValue{Hidden: true}
	delete(source.values, "PUBLIC_URL")
	setSecret(t, app, "A", canarySyncValue+"3")
	wantScreen(t, "notes", syncText(t, app, 0, pull...), `
Pulled 2 keys from Infisical.

Profile      demo
Environment  common
Remote       devtools-test / dev

Kind    Key         Action
secret  API_TOKEN   add
secret  STRIPE_KEY  update

Not changed: 1 changed in vault.

On both sides but not shared: PRIVATE.

Deleted in Infisical, kept in vault: PUBLIC_URL.

Not stored: HIDDEN (no permission to read it), my-key (not a valid variable
name).

Next: Preview sharing the keys that exist on both sides.
  devtools values pull infisical --all --dry-run
Put the deleted keys back in Infisical, or remove them from the vault with
variable unset.
  devtools values push infisical --key PUBLIC_URL`)

	source.set("A", canarySyncValue+"4", "NEW_KEY", canarySyncValue)
	delete(source.values, "HIDDEN")
	delete(source.values, "my-key")
	wantScreen(t, "conflict preview", syncText(t, app, 0, append(pull, "--dry-run")...), `
Preview: Pull from Infisical.

Profile      demo
Environment  common
Remote       devtools-test / dev

Kind    Key      State                  Action
secret  A        Changed on both sides  conflict
secret  NEW_KEY  Only in Infisical      add

Not changed: 2 in sync.

On both sides but not shared: PRIVATE.

Deleted in Infisical, kept in vault: PUBLIC_URL.

No changes were applied.

This preview cannot be applied until its conflicts are resolved.

Next: Preview taking the Infisical values.
  devtools values pull infisical --key A --overwrite --dry-run
Preview keeping the vault values.
  devtools values push infisical --key A --overwrite --dry-run`)
	wantScreen(t, "conflict", syncText(t, app, 3, append(pull, "--all")...), `
Error: 2 keys have different values in the vault and Infisical. Nothing was
changed.

Profile      demo
Environment  common
Remote       devtools-test / dev

Key      State
A        Changed on both sides
PRIVATE  Not shared

Next: Preview taking the Infisical values.
  devtools values pull infisical --all --overwrite --dry-run
Preview keeping the vault values.
  devtools values push infisical --all --overwrite --dry-run`)
	wantScreen(t, "unknown key", syncText(t, app, 3, append(pull, "--key", "TYPO_KEY")...), `
Error: 1 key is not in Infisical. Nothing was changed.

Profile      demo
Environment  common
Remote       devtools-test / dev

Key       State
TYPO_KEY  Not found

Next: List the keys that can be pulled.
  devtools values pull infisical --dry-run`)

	source.set("PRIVATE", canarySyncValue)
	wantScreen(t, "shared", syncText(t, app, 0, append(pull, "--key", "PRIVATE")...), `
Shared 1 key with Infisical. The value was already the same.

Profile      demo
Environment  common
Remote       devtools-test / dev

Kind    Key      Action
secret  PRIVATE  share`)
	wantScreen(t, "other place", syncText(t, app, 3, append(pull, "--remote-env", "prod")...), `
Error: This environment is already linked to another Infisical location.

Profile      demo
Environment  common
Remote       devtools-test / dev

Next: Unlink it before choosing another location.
  devtools values unlink infisical`)
}

func TestValuesPullProviderErrors(t *testing.T) {
	app, source := syncApp(t)
	pull := []string{"values", "pull", "infisical"}
	place := append(pull[:3:3], "--remote-project", "id-1", "--remote-env", "dev", "--remote-path", "/web/", "--remote-host", "https://infisical.example.com/")
	source.reads = &valuesync.Failure{Code: valuesync.AccessDenied, Reason: valuesync.NotFoundOrDenied, Program: "infisical", Fix: []string{"infisical", "login", "status"}}
	if screen := syncText(t, app, 3, place...); strings.Contains(screen, "Unlink") {
		t.Errorf("suggested to unlink what is not linked:\n%s", screen)
	}
	source.reads = nil
	syncText(t, app, 0, place...)
	for name, tc := range map[string]struct {
		failure valuesync.Failure
		signIn  bool
		screen  string
	}{
		"missing": {valuesync.Failure{Code: valuesync.CLIMissing, Reason: valuesync.CommandNotFound, Program: "infisical", Required: "0.46.4", Fix: []string{"brew", "install", "infisical/get-cli/infisical"}}, true, `
Error: The infisical command is not installed.
{scope}
Next: Install it, then run this command again.
Manual step:
  brew install infisical/get-cli/infisical`},
		"missing without a package manager": {valuesync.Failure{Code: valuesync.CLIMissing, Reason: valuesync.CommandNotFound, Program: "infisical", Required: "0.46.4", Help: "https://infisical.com/docs/cli/install"}, true, `
Error: The infisical command is not installed.
{scope}
Next: Install it as described at https://infisical.com/docs/cli/install, then
run this command again.`},
		"too old": {valuesync.Failure{Code: valuesync.CLIOutdated, Reason: valuesync.VersionMismatched, Program: "infisical", Observed: "0.41.0", Required: "0.46.4", Fix: []string{"brew", "upgrade", "infisical"}}, true, `
Error: infisical 0.41.0 is too old. Version 0.46.4 or later is required.
{scope}
Next: Update it, then run this command again.
Manual step:
  brew upgrade infisical`},
		"signed out": {valuesync.Failure{Code: valuesync.LoginRequired, Reason: valuesync.SignedOut, Program: "infisical", Fix: []string{"infisical", "login"}}, true, `
Error: Infisical is not signed in.
{scope}
Next: Sign in with the browser, then run this command again.
Manual step:
  infisical login`},
		"expired": {valuesync.Failure{Code: valuesync.LoginRequired, Reason: valuesync.SessionExpired, Program: "infisical", Fix: []string{"infisical", "login"}}, true, `
Error: The Infisical sign-in has expired.
{scope}
Next: Sign in with the browser, then run this command again.
Manual step:
  infisical login`},
		"denied": {valuesync.Failure{Code: valuesync.AccessDenied, Reason: valuesync.NotFoundOrDenied, Program: "infisical", Fix: []string{"infisical", "login", "status"}}, false, `
Error: The signed-in Infisical account cannot read this location, or it no
longer exists.
{scope}
Next: Check which account is signed in.
Manual step:
  infisical login status
Unlink it to choose another location.
  devtools values unlink infisical`},
		"offline": {valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.Offline, Program: "infisical"}, false, `
Error: Infisical could not be reached. Nothing was changed, and commands keep
using the vault values.
{scope}
Next: Run it again when the connection is back.
  devtools values pull infisical`},
		"slow": {valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.Timeout, Program: "infisical"}, false, `
Error: Infisical did not answer in time. Nothing was changed, and commands keep
using the vault values.
{scope}
Next: Run it again later.
  devtools values pull infisical`},
		"unreadable": {valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.InvalidResponse, Program: "infisical"}, false, `
Error: The answer from the infisical command could not be read. Nothing was
changed, and commands keep using the vault values.
{scope}
Next: Run it again. If this repeats, check that the infisical command works on
its own.
  devtools values pull infisical`},
	} {
		source.signIn, source.reads = nil, nil
		if tc.signIn {
			source.signIn = &tc.failure
		} else {
			source.reads = &tc.failure
		}
		const scope = `
Profile      demo
Environment  common
Remote       devtools-test / dev
Folder       /web
Server       https://infisical.example.com
`
		wantScreen(t, name, syncText(t, app, 3, pull...), strings.ReplaceAll(tc.screen, "{scope}", scope))
		checkSyncFailure(t, app, tc.failure.Code, tc.failure.Reason, pull...)
	}
}

// checkSyncFailure validates the public error against the published schema.
func checkSyncFailure(t *testing.T, app *App, code, reason string, args ...string) map[string]any {
	t.Helper()
	return checkFailure(t, app, 3, code, reason, args...)
}

func checkFailure(t *testing.T, app *App, want int, code, reason string, args ...string) map[string]any {
	t.Helper()
	exit, out, diagnostic := invoke(t, app, "", args...)
	decoded, issue := configcontract.Decode([]byte(diagnostic))
	if exit != want || out != "" || issue != nil {
		t.Fatalf("%v: exit %d, stdout %q, stderr %q", args, exit, out, diagnostic)
	}
	if issues := configcontract.Validate("Failure", decoded); len(issues) != 0 {
		t.Errorf("%v: %v\n%s", args, issues, diagnostic)
	}
	var failure struct {
		Error struct {
			Code    string
			Details map[string]any
		}
	}
	if err := json.Unmarshal([]byte(diagnostic), &failure); err != nil || failure.Error.Code != code || failure.Error.Details["reason"] != reason {
		t.Errorf("%v: %s", args, diagnostic)
	}
	return failure.Error.Details
}

func TestValuesPullContract(t *testing.T) {
	app, source := syncApp(t)
	pull := []string{"values", "pull", "infisical", "--profile", "demo"}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("urn:pull", outputData(t, app, []string{"schema", "values", "pull"})["output_schema"]); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("urn:pull")
	if err != nil {
		t.Fatal(err)
	}
	result := func(args ...string) map[string]any {
		t.Helper()
		data := outputData(t, app, append(pull[:len(pull):len(pull)], args...))
		if err := schema.Validate(data); err != nil {
			t.Errorf("%v: %v", args, err)
		}
		return data
	}

	details := checkSyncFailure(t, app, "provider_not_linked", "link_missing", append(pull, "--remote-project", "id-1", "--key", "A")...)
	remedy := details["remedies"].([]any)[0].(map[string]any)
	if remedy["state"] != "needs_input" || len(remedy["required_inputs"].([]any)) != 1 || len(remedy["inputs"].([]any)) != 1 || remedy["bindings"].(map[string]any)["profile"] != "demo" {
		t.Errorf("remedy %v", remedy)
	}
	details = checkSyncFailure(t, app, "provider_access_denied", "not_found_or_denied", append(pull, "--remote-project", "id-1", "--remote-env", "typo")...)
	if choices := details["facts"].(map[string]any)["remote_choices"].([]any); len(choices) != 1 {
		t.Errorf("choices %v", choices)
	}
	projects := source.projects
	source.projects = []valuesync.Project{}
	if details = checkSyncFailure(t, app, "provider_not_linked", "no_projects", pull...); len(details["remedies"].([]any)) != 0 {
		t.Errorf("a pull cannot fix an account without projects: %v", details["remedies"])
	}
	source.projects = projects

	// Followed as printed, each suggested command leads to the next state.
	source.set("NEXT_PUBLIC_TOKEN", "1", "B", "2")
	preview := result("--remote-project", "id-1", "--remote-env", "dev", "--dry-run", "--var", "B")
	if preview["changed"] != false || preview["applicable"] != true || preview["dry_run"] != true || preview["link_created"] != false {
		t.Errorf("preview %v", preview)
	}
	if items := outputData(t, app, []string{"secret", "list"})["items"].([]any); len(items) != 0 {
		t.Errorf("a preview stored %v", items)
	}
	apply, _ := stringsOf(preview["next_actions"].([]any)[0].(map[string]any)["argv"])
	applied := outputData(t, app, apply[1:])
	if applied["changed"] != true || applied["link_created"] != true || len(applied["next_actions"].([]any)) != 0 || len(applied["warnings"].([]any)) != 1 {
		t.Errorf("applied %v", applied)
	}
	if err := schema.Validate(applied); err != nil {
		t.Error(err)
	}
	if again := result(); again["changed"] != false || again["warnings"] != nil {
		t.Errorf("repeated pull %v", again)
	}
	setSecret(t, app, "NEXT_PUBLIC_TOKEN", "vault")
	source.set("NEXT_PUBLIC_TOKEN", "remote")
	details = checkSyncFailure(t, app, "sync_conflict", "values_differ", pull...)
	argv, _ := stringsOf(details["remedies"].([]any)[0].(map[string]any)["argv"])
	preview = outputData(t, app, argv[1:])
	argv, _ = stringsOf(preview["next_actions"].([]any)[0].(map[string]any)["argv"])
	if resolved := outputData(t, app, argv[1:]); resolved["changed"] != true || result()["changed"] != false {
		t.Errorf("following the guidance did not resolve the conflict: %v", resolved)
	}
	checkSyncFailure(t, app, "key_not_found", "not_in_remote", append(pull, "--var", "TYPO")...)
}

func stringsOf(value any) ([]string, bool) {
	items, ok := value.([]any)
	result := []string{}
	for _, item := range items {
		text, isText := item.(string)
		ok = ok && isText
		result = append(result, text)
	}
	return result, ok
}

func TestValuesPullInput(t *testing.T) {
	app, source := syncApp(t)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no provider":       {[]string{}, `"reason":"missing_argument"`},
		"other provider":    {[]string{"doppler"}, `"reason":"invalid_value"`},
		"key and all":       {[]string{"infisical", "--key", "A", "--all"}, "Choose --key or --all."},
		"overwrite alone":   {[]string{"infisical", "--overwrite"}, "--overwrite requires --key or --all."},
		"relative folder":   {[]string{"infisical", "--remote-path", "web"}, `"field":"remote-path"`},
		"host with account": {[]string{"infisical", "--remote-host", "https://user@example.com"}, `"field":"remote-host"`},
		"unknown env":       {[]string{"infisical", "--env", "nope"}, `"code":"env_not_found"`},
	} {
		code, _, diagnostic := invoke(t, app, "", append([]string{"values", "pull"}, tc.args...)...)
		if code == 0 || !strings.Contains(diagnostic, tc.want) {
			t.Errorf("%s: exit %d, %s", name, code, diagnostic)
		}
	}
	if screen := syncText(t, app, 2, "values", "pull"); !strings.Contains(screen, "requires a provider argument") || !strings.Contains(screen, "Choose infisical.") {
		t.Errorf("missing provider: %s", screen)
	}
	if code, _, diagnostic := invoke(t, app, "", "vault", "lock"); code != 0 {
		t.Fatal(diagnostic)
	}
	if code, _, diagnostic := invoke(t, app, "", "values", "pull", "infisical", "--env", "x"); code != 3 || !strings.Contains(diagnostic, `"code":"vault_locked"`) || !strings.Contains(diagnostic, `"unlock"`) {
		t.Errorf("locked vault: %d %s", code, diagnostic)
	}
	if source.calls != 0 {
		t.Errorf("the provider was asked %d times", source.calls)
	}
}
