package cli

import (
	"context"
	"slices"
	"strings"
	"testing"

	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/jinyongp/devtools/internal/valuesync"
)

const pushScope = `
Profile      demo
Environment  common
Remote       devtools-test / dev
`

func TestValuesPushScreens(t *testing.T) {
	app, source := syncApp(t)
	push := []string{"values", "push", "infisical"}
	linked := append(push[:3:3], "--remote-project", "devtools-test-2p-dg", "--remote-env", "dev")
	screen := func(name string, exit int, want string, args ...string) {
		t.Helper()
		wantScreen(t, name, syncText(t, app, exit, args...), strings.ReplaceAll(want, "{scope}", pushScope))
	}
	setSecret(t, app, "API_TOKEN", canarySyncValue)
	setSecret(t, app, "DB_URL", canarySyncValue)

	screen("first push", 0, `
No changes to Infisical.

Profile      demo
Environment  common
Remote       devtools-test / dev (newly linked)

Not changed: 2 only in vault.

Next: Preview sharing every key, or name each one with --key.
  devtools values push infisical --all --dry-run`, linked...)
	screen("push a key", 0, `
Pushed 1 key to Infisical.
{scope}
Kind    Key        Action
secret  API_TOKEN  add`, append(push, "--key", "API_TOKEN")...)

	setSecret(t, app, "API_TOKEN", canarySyncValue+"2")
	screen("changed", 0, `
Pushed 1 key to Infisical.
{scope}
Kind    Key        Action
secret  API_TOKEN  update

Not changed: 1 only in vault.`, push...)

	source.set("DB_URL", canarySyncValue, "THEIRS", canarySyncValue)
	setSecret(t, app, "DEBUG", "")
	screen("preview of all", 0, `
Preview: Push to Infisical.
{scope}
Kind    Key     State       Action
secret  DB_URL  Not shared  share

Not changed: 1 in sync, 1 only in Infisical.

Not pushed: DEBUG (empty values are not accepted).

No changes were applied.

Next: Apply this push.
  devtools values push infisical --all`, append(push, "--all", "--dry-run")...)
	screen("only shared", 0, `
Shared 1 key with Infisical. The value was already the same.
{scope}
Kind    Key     Action
secret  DB_URL  share

Not changed: 1 in sync, 1 only in Infisical.

Not pushed: DEBUG (empty values are not accepted).`, append(push, "--all")...)

	setSecret(t, app, "CERT", canarySyncValue+"\n\n")
	screen("unsupported", 3, `
Error: 2 keys cannot be pushed to Infisical. Nothing was changed.
{scope}
Key    Reason
CERT   Spaces or line breaks around the value would be removed
DEBUG  Empty values are not accepted

Next: Change the values, or leave these keys out.`, append(push, "--key", "CERT", "--key", "DEBUG")...)

	syncText(t, app, 0, "env", "create", "local")
	if code, _, diagnostic := invoke(t, app, canarySyncValue, "secret", "set", "LOCAL_ONLY", "--env", "local", "--stdin"); code != 0 {
		t.Fatal(diagnostic)
	}
	source.set("API_TOKEN", canarySyncValue+"3")
	setSecret(t, app, "API_TOKEN", canarySyncValue+"4")
	screen("conflict", 3, `
Error: 1 key has different values in the vault and Infisical. Nothing was
changed.
{scope}
Key        State
API_TOKEN  Changed on both sides

Next: Preview taking the Infisical values.
  devtools values pull infisical --key API_TOKEN --overwrite --dry-run
Preview keeping the vault values.
  devtools values push infisical --key API_TOKEN --overwrite --dry-run`, push...)
	screen("not in the vault", 3, `
Error: 1 key is not in the vault. Nothing was changed.
{scope}
Key       State
TYPO_KEY  Not found

Next: List the keys in the vault.
  devtools values list`, append(push, "--key", "TYPO_KEY")...)
	screen("inherited", 3, `
Error: 2 keys come from common, not from local. Nothing was changed.

Profile      demo
Environment  local
Remote       devtools-test / prod

Key        Reason
API_TOKEN  Only common has a value
DB_URL     Only common has a value

Next: Preview pushing the common values instead.
  devtools values push infisical --key API_TOKEN --key DB_URL --dry-run`, append(push, "--env", "local", "--remote-project", "devtools-test-2p-dg", "--remote-env", "prod", "--key", "DB_URL", "--key", "API_TOKEN")...)
	if got := app.dynamicCandidates([]string{"values", "push", "--env", "local", "--key", ""}); !slices.Equal(got, []string{"LOCAL_ONLY"}) {
		t.Errorf("completion of a key to push from local: %q", got)
	}
	screen("still in the vault", 3, `
Error: 1 key is still in the vault. Nothing was changed.
{scope}
Key     State
DB_URL  In sync

Next: Remove DB_URL from the vault first.
  devtools secret unset DB_URL`, append(push, "--delete", "DB_URL")...)
	screen("not shared", 3, `
Error: 1 key is not shared with Infisical. Nothing was changed.
{scope}
Key     State
THEIRS  Only in Infisical

Next: List the shared keys.
  devtools values status infisical`, append(push, "--delete", "THEIRS")...)
	syncText(t, app, 0, append(push, "--key", "API_TOKEN", "--overwrite")...)

	if code, _, diagnostic := invoke(t, app, "", "secret", "unset", "DB_URL"); code != 0 {
		t.Fatal(diagnostic)
	}
	screen("deleted in the vault", 0, `
No changes to Infisical.
{scope}
Not changed: 1 in sync, 2 only in vault, 1 only in Infisical.

Deleted in vault, kept in Infisical: DB_URL.

Next: Preview deleting them from Infisical, or bring them back with values pull
--key.
  devtools values push infisical --delete DB_URL --dry-run`, push...)
	source.set("DB_URL", canarySyncValue+"5")
	screen("changed after the deletion", 3, `
Error: 1 key changed in Infisical after it was deleted in the vault. Nothing was
changed.
{scope}
Key     State
DB_URL  Deleted in vault

Next: Preview deleting the changed value.
  devtools values push infisical --delete DB_URL --overwrite --dry-run
Bring the value back to the vault instead.
  devtools values pull infisical --key DB_URL`, append(push, "--delete", "DB_URL")...)
	screen("deletion preview", 0, `
Preview: Push to Infisical.
{scope}
Kind    Key     State             Action
secret  DB_URL  Deleted in vault  delete

No changes were applied.

Next: Apply this push.
  devtools values push infisical --delete DB_URL --overwrite`, append(push, "--delete", "DB_URL", "--overwrite", "--dry-run")...)
	screen("deletion", 0, `
Deleted 1 key from Infisical.
{scope}
Kind    Key     Action
secret  DB_URL  delete`, append(push, "--delete", "DB_URL", "--overwrite")...)
	if _, exists := source.values["DB_URL"]; exists {
		t.Error("the key is still at the provider")
	}
}

func TestValuesPushProviderErrors(t *testing.T) {
	app, source := syncApp(t)
	push := []string{"values", "push", "infisical"}
	projects := source.projects
	source.projects = []valuesync.Project{}
	wantScreen(t, "no projects", syncText(t, app, 3, push...), `
Error: This Infisical account has no projects.

Profile      demo
Environment  common

Next: Create a project, then run this command again.
Manual step:
  infisical secrets-manager projects create --name demo`)
	source.projects = projects
	syncText(t, app, 0, append(push, "--remote-project", "id-1", "--remote-env", "dev")...)
	for _, key := range []string{"A", "B", "C", "D"} {
		setSecret(t, app, key, canarySyncValue)
	}
	fail := func(code, reason string) *valuesync.Failure {
		return &valuesync.Failure{Code: code, Reason: reason, Program: "infisical", Fix: []string{"infisical", "login", "status"}}
	}
	limited := fail(valuesync.Unavailable, valuesync.RateLimited)
	limited.Fix = nil
	for _, tc := range []struct {
		name     string
		accepted int
		failure  error
		reads    error // the provider cannot confirm the changes
		exit     int
		code     string
		reason   string
		effects  string
		screen   string
	}{
		{"denied", 0, fail(valuesync.AccessDenied, valuesync.WriteDenied), nil, 3, "provider_access_denied", "write_denied", "none", `
Error: The signed-in Infisical account cannot change values in this location.
Nothing was changed.
{scope}
Next: Check which account is signed in.
Manual step:
  infisical login status
Unlink it to choose another location.
  devtools values unlink infisical`},
		{"unknown", 1, &valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.Timeout}, limited, 3, "push_outcome_unknown", "timeout", "unknown", `
Error: Infisical stopped responding while keys were being pushed.
{scope}
Not confirmed: A, B, C, D.

Changes may have been applied. Check the current state before trying again.

Next: Compare both sides again.
  devtools values push infisical --dry-run`},
		{"limited", 2, limited, nil, 3, "push_incomplete", "rate_limited", "partial", `
Error: Pushed 2 of 4 keys before Infisical limited requests.
{scope}
Not pushed: C, D.

Some changes were applied.

Next: Run it again in a minute to push the remaining keys.
  devtools values push infisical --all`},
		{"canceled", 1, context.Canceled, limited, 130, "canceled", "canceled", "unknown", `
Error: Execution canceled.
{scope}
Not confirmed: A, B, C, D.

Changes may have been applied. Check the current state before trying again.

Next: Compare both sides again.
  devtools values push infisical --dry-run`},
	} {
		app.valueProviders = []valuesync.Provider{&confirming{syncSource: source, reads: tc.reads}}
		source.values, source.writes, source.accepted = map[string]valuesync.RemoteValue{}, tc.failure, tc.accepted
		wantScreen(t, tc.name, syncText(t, app, tc.exit, append(push, "--all")...), strings.ReplaceAll(tc.screen, "{scope}", pushScope))
		source.values = map[string]valuesync.RemoteValue{}
		if details := checkFailure(t, app, tc.exit, tc.code, tc.reason, append(push, "--all")...); details["effects"] != tc.effects {
			t.Errorf("%s: effects %v", tc.name, details["effects"])
		}
	}
	// Following the guidance finishes the push.
	source.writes = nil
	app.valueProviders = []valuesync.Provider{source}
	syncText(t, app, 0, append(push, "--all")...)
	if len(source.values) != 4 {
		t.Errorf("remote %v", source.values)
	}

	remove := push
	for _, key := range []string{"A", "B", "C", "D"} {
		if code, _, diagnostic := invoke(t, app, "", "secret", "unset", key); code != 0 {
			t.Fatal(diagnostic)
		}
		remove = append(remove[:len(remove):len(remove)], "--delete", key)
	}
	source.writes, source.accepted = limited, 2
	wantScreen(t, "deletion limited", syncText(t, app, 3, remove...), strings.ReplaceAll(`
Error: Deleted 2 of 4 keys before Infisical limited requests.
{scope}
Not deleted: C, D.

Some changes were applied.

Next: Run it again in a minute to delete the remaining keys.
  devtools values push infisical --delete C --delete D`, "{scope}", pushScope))
	source.writes = nil
	syncText(t, app, 0, append(push, "--delete", "C", "--delete", "D")...)
	if len(source.values) != 0 {
		t.Errorf("remote %v", source.values)
	}
}

// confirming fails the reading that follows a change.
type confirming struct {
	*syncSource
	reads   error
	changed bool
}

func (c *confirming) Create(ctx context.Context, remote valuesync.Remote, texts map[string]string) error {
	c.changed = true
	return c.syncSource.Create(ctx, remote, texts)
}
func (c *confirming) Read(ctx context.Context, remote valuesync.Remote, origins bool) (map[string]valuesync.RemoteValue, error) {
	if c.changed {
		c.changed = false
		if c.reads != nil {
			return nil, c.reads
		}
	}
	return c.syncSource.Read(ctx, remote, origins)
}

func TestValuesPushContract(t *testing.T) {
	app, source := syncApp(t)
	push := []string{"values", "push", "infisical", "--profile", "demo"}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("urn:push", outputData(t, app, []string{"schema", "values", "push"})["output_schema"]); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("urn:push")
	if err != nil {
		t.Fatal(err)
	}
	result := func(args []string) map[string]any {
		t.Helper()
		data := outputData(t, app, args)
		if err := schema.Validate(data); err != nil {
			t.Errorf("%v: %v", args, err)
		}
		return data
	}
	follow := func(actions any, index int) []string {
		t.Helper()
		argv, _ := stringsOf(actions.([]any)[index].(map[string]any)["argv"])
		return argv[1:]
	}
	setSecret(t, app, "A", "1")
	setSecret(t, app, "BLANK", " ")
	// Each suggested command leads to the next state.
	preview := result(append(push, "--remote-project", "id-1", "--remote-env", "dev", "--dry-run"))
	preview = result(follow(preview["next_actions"], 0))
	if preview["dry_run"] != true || preview["changed"] != false || len(source.values) != 0 {
		t.Fatalf("preview %v", preview)
	}
	applied := result(follow(preview["next_actions"], 0))
	if applied["changed"] != true || applied["link_created"] != true || source.values["A"].Text != "1" || len(source.values) != 1 {
		t.Errorf("applied %v, remote %v", applied, source.values)
	}
	setSecret(t, app, "A", "2")
	source.set("A", "3")
	details := checkSyncFailure(t, app, "sync_conflict", "values_differ", push...)
	preview = result(follow(details["remedies"], 1))
	result(follow(preview["next_actions"], 0))
	if source.values["A"].Text != "2" {
		t.Errorf("following the guidance did not keep the vault value: %v", source.values)
	}
	details = checkSyncFailure(t, app, "key_still_in_vault", "key_still_in_vault", append(push, "--delete", "A")...)
	if code, _, diagnostic := invoke(t, app, "", follow(details["remedies"], 0)...); code != 0 {
		t.Fatal(diagnostic)
	}
	result(follow(result(follow(result(push)["next_actions"], 0))["next_actions"], 0))
	if len(source.values) != 0 {
		t.Errorf("remote %v", source.values)
	}
	details = checkSyncFailure(t, app, "value_not_supported", "value_not_supported", append(push, "--key", "BLANK")...)
	if items := details["facts"].(map[string]any)["sync_items"].([]any); items[0].(map[string]any)["reason"] != "empty_value" {
		t.Errorf("items %v", items)
	}
	details = checkSyncFailure(t, app, "key_not_found", "not_in_vault", append(push, "--key", "NONE")...)
	if code, _, diagnostic := invoke(t, app, "", follow(details["remedies"], 0)...); code != 0 {
		t.Error(diagnostic)
	}

	for name, args := range map[string][]string{
		"key and all":     {"--key", "A", "--all"},
		"key and delete":  {"--key", "A", "--delete", "B"},
		"all and delete":  {"--all", "--delete", "B"},
		"overwrite alone": {"--overwrite"},
	} {
		if code, _, diagnostic := invoke(t, app, "", append(push, args...)...); code != 2 || !strings.Contains(diagnostic, "--delete") {
			t.Errorf("%s: exit %d, %s", name, code, diagnostic)
		}
	}
}
