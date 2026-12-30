package cli

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/prompt"
	"github.com/jinyongp/devtools/internal/valuesync"
)

var shownTime = regexp.MustCompile(`\d{4}-\d\d-\d\d \d\d:\d\d:\d\d[+-]\d\d:\d\d`)

func TestValuesStatusAndUnlinkScreens(t *testing.T) {
	app, source := syncApp(t)
	screen := func(name string, exit int, want string, args ...string) {
		t.Helper()
		got := shownTime.ReplaceAllString(syncText(t, app, exit, args...), "TIME")
		wantScreen(t, name, got, strings.ReplaceAll(want, "{scope}", pushScope))
	}
	screen("no link", 0, `
Value sync for demo

No provider is linked.

Next: Link Infisical by pulling from it.
  devtools values pull infisical`, "values", "status")
	screen("unlink without a link", 0, `
Infisical is not linked.

Profile      demo
Environment  common`, "values", "unlink", "infisical")

	source.set("API_TOKEN", canarySyncValue, "DB_URL", canarySyncValue, "OLD_KEY", canarySyncValue)
	syncText(t, app, 0, "values", "pull", "infisical", "--remote-project", "id-1", "--remote-env", "dev")
	calls := source.calls
	setSecret(t, app, "API_TOKEN", canarySyncValue+"2")
	setSecret(t, app, "MINE", canarySyncValue)
	if code, _, diagnostic := invoke(t, app, "", "secret", "unset", "OLD_KEY"); code != 0 {
		t.Fatal(diagnostic)
	}
	screen("status", 0, `
Value sync for demo

Provider     Infisical
Environment  common
Remote       devtools-test / dev
Last synced  TIME

Kind    Key        State
secret  API_TOKEN  Changed in vault
secret  DB_URL     No changes
secret  OLD_KEY    Deleted in vault

Not shared: 1 key.

Compared with the last sync. The provider was not contacted.

Next: Preview pushing the vault changes.
  devtools values push infisical --dry-run`, "values", "status")
	for _, tc := range [][]string{
		{"values unlink --key", "API_TOKEN", "DB_URL"},
		{"values unlink --key DB_URL --key", "API_TOKEN"},
		{"values push --delete", "OLD_KEY"},
		{"values unlink --env typo --key"},
		{"values status", "infisical"},
	} {
		if got := app.dynamicCandidates(append(strings.Fields(tc[0]), "")); !slices.Equal(got, tc[1:]) && len(got)+len(tc) > 1 {
			t.Errorf("completion of %q: %q", tc[0], got)
		}
	}
	screen("unlink a private key", 3, `
Error: 1 key is not shared with Infisical. Nothing was changed.
{scope}
Key   State
MINE  Only in vault

Next: List the shared keys.
  devtools values status infisical`, "values", "unlink", "--key", "MINE")
	screen("unlink a deleted key", 3, `
Error: 1 key is not in the vault. Nothing was changed.
{scope}
Key      State
OLD_KEY  Deleted in vault

Next: Preview deleting it from Infisical, or bring it back with values pull
--key.
  devtools values push infisical --delete OLD_KEY --dry-run`, "values", "unlink", "--key", "OLD_KEY", "--key", "DB_URL")
	screen("unlink a key", 0, `
Stopped sharing 1 key with Infisical.
{scope}
No longer shared: API_TOKEN.

Values in the vault and in Infisical were kept.`, "values", "unlink", "--key", "API_TOKEN")
	screen("unlink", 0, `
Unlinked Infisical.
{scope}
No longer shared: DB_URL, OLD_KEY.

Values in the vault and in Infisical were kept.`, "values", "unlink")
	syncText(t, app, 0, "values", "pull", "infisical", "--remote-project", "id-1", "--remote-env", "dev")
	calls = source.calls
	profiles, _ := app.dataDirectory()
	records, err := filepath.Glob(filepath.Join(filepath.Dir(profiles), "value-links", "*.json"))
	if err != nil || len(records) != 1 {
		t.Fatal(records, err)
	}
	if err = os.WriteFile(records[0], []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"values", "status"}, {"values", "pull"}, {"values", "push", "infisical", "--dry-run"}, {"values", "unlink", "--key", "DB_URL"}} {
		screen("damaged record", 3, `
Error: The record of linked providers cannot be read. Vault values are not
affected.

Profile      demo
Environment  common

Next: Forget all links of this profile, then pull or push again to link.
  devtools values unlink --profile demo`, args...)
	}
	screen("unlink a damaged record", 0, `
Removed the unreadable record of linked providers.

Profile  demo

No environment of this profile is linked now. Values in the vault and at the
provider were kept.

Next: Link Infisical again by pulling from it.
  devtools values pull infisical --profile demo`, "values", "unlink", "--profile", "demo")
	if source.calls != calls {
		t.Error("status or unlink contacted the provider")
	}
	if len(source.values) != 3 {
		t.Errorf("remote %v", source.values)
	}
	if code, _, _ := invoke(t, app, "", "values", "status", "--env", "typo"); code != 3 {
		t.Errorf("an unknown environment exits %d", code)
	}
}

func TestValuesStatusAndUnlinkContract(t *testing.T) {
	app, source := syncApp(t)
	result := func(args ...string) map[string]any {
		t.Helper()
		compiler := jsonschema.NewCompiler()
		if err := compiler.AddResource("urn:link", outputData(t, app, []string{"schema", "values", args[1]})["output_schema"]); err != nil {
			t.Fatal(err)
		}
		schema, err := compiler.Compile("urn:link")
		if err != nil {
			t.Fatal(err)
		}
		data := outputData(t, app, args)
		if err := schema.Validate(data); err != nil {
			t.Errorf("%v: %v", args, err)
		}
		return data
	}
	result("values", "status")
	if data := result("values", "unlink", "infisical"); data["changed"] != false || data["unlinked"] != false || data["remote"] != nil {
		t.Errorf("without a link: %v", data)
	}
	if code, _, diagnostic := invoke(t, app, "", "env", "create", "local"); code != 0 {
		t.Fatal(diagnostic)
	}
	source.set("A", "1")
	for _, env := range [][]string{nil, {"--env", "local"}} {
		result(append([]string{"values", "pull", "infisical", "--remote-project", "id-1", "--remote-env", "dev"}, env...)...)
	}
	setSecret(t, app, "A", "2")
	data := result("values", "status")
	if items := data["items"].([]any); len(items) != 2 || data["complete"] != true {
		t.Fatalf("status %v", data)
	}
	// Only the changed environment is suggested, and the command works.
	actions := data["next_actions"].([]any)
	argv, _ := stringsOf(actions[0].(map[string]any)["argv"])
	if len(actions) != 1 || !slices.Equal(argv, []string{"devtools", "values", "push", "infisical", "--dry-run"}) {
		t.Errorf("actions %v", actions)
	}
	if data = result("values", "status", "infisical", "--env", "local"); len(data["items"].([]any)) != 1 || len(data["next_actions"].([]any)) != 0 {
		t.Errorf("one environment: %v", data)
	}
	// Another provider has its own links.
	app.valueProviders = append(app.valueProviders, otherSource{source})
	for i := range app.commands {
		if arguments := app.commands[i].Arguments; len(arguments) > 0 && arguments[0].Name == "provider" {
			app.commands[i].Arguments = []Argument{app.providerArgument()}
		}
	}
	result("values", "pull", "other", "--remote-project", "id-1", "--remote-env", "prod")
	for provider, want := range map[string]int{"infisical": 2, "other": 1} {
		if data = result("values", "status", provider); len(data["items"].([]any)) != want {
			t.Errorf("status of %s: %v", provider, data)
		}
	}
	result("values", "unlink", "other")

	setSecret(t, app, "GONE", "1")
	result("values", "push", "--key", "GONE")
	if code, _, diagnostic := invoke(t, app, "", "secret", "unset", "GONE"); code != 0 {
		t.Fatal(diagnostic)
	}
	for _, tc := range [][]string{{"values push --delete", "GONE"}, {"values push --env local --delete"}} {
		if got := app.dynamicCandidates(append(strings.Fields(tc[0]), "")); !slices.Equal(got, tc[1:]) && len(got)+len(tc) > 1 {
			t.Errorf("completion of %q: %q", tc[0], got)
		}
	}
	result("values", "push", "--key", "A", "--overwrite")
	if data = result("values", "status", "--env", "local"); len(data["next_actions"].([]any)) != 0 {
		t.Errorf("a change in another environment: %v", data)
	}
	if data = result("values", "status"); len(data["next_actions"].([]any)) != 1 {
		t.Errorf("a removed key has no next step: %v", data)
	}
	if data = result("values", "unlink", "--env", "local"); data["unlinked"] != true || data["changed"] != true || len(data["items"].([]any)) != 1 {
		t.Errorf("unlink %v", data)
	}
	if data = result("values", "unlink", "--key", "A"); data["unlinked"] != false || data["changed"] != true {
		t.Errorf("unlink a key %v", data)
	}
	// The key is only in both places now, so a plain push leaves it alone.
	source.set("A", "1")
	if data = result("values", "push"); data["changed"] != false || source.values["A"].Text != "1" {
		t.Errorf("push after unlink %v", data)
	}
	if code, _, diagnostic := invoke(t, app, "", "vault", "lock"); code != 0 {
		t.Fatal(diagnostic)
	}
	data = result("values", "status")
	if data["complete"] != false || len(data["items"].([]any)) != 1 || data["next_actions"].([]any)[0].(map[string]any)["message"] != "Unlock the vault to check for changes." {
		t.Errorf("locked status %v", data)
	}
}

// otherSource is the same service under another name.
type otherSource struct{ *syncSource }

func (otherSource) Name() string  { return "other" }
func (otherSource) Title() string { return "Other" }

// answers replaces the terminal by prepared choices.
func answers(t *testing.T, name string, choose ...func(prompt.Question) (int, error)) *[]string {
	t.Helper()
	for _, name := range append(presentation.AgentVariables[:], "CI") {
		t.Setenv(name, "")
	}
	asked := []string{}
	terminal, choice, line := terminalStreams, askSyncChoice, askSyncName
	t.Cleanup(func() { terminalStreams, askSyncChoice, askSyncName = terminal, choice, line })
	terminalStreams = func(IO) bool { return true }
	askSyncChoice = func(_ context.Context, _ prompt.Streams, q prompt.Question) (int, error) {
		labels := []string{}
		for _, choice := range q.Choices {
			labels = append(labels, choice.Label)
		}
		asked = append(asked, q.Notice+q.Label+": "+strings.Join(labels, ", "))
		if len(choose) == 0 {
			t.Fatalf("unexpected question %q", asked)
		}
		next := choose[0]
		choose = choose[1:]
		return next(q)
	}
	askSyncName = func(_ context.Context, _ prompt.Streams, question string) (string, error) {
		asked = append(asked, question)
		return name, nil
	}
	return &asked
}

func pick(label string) func(prompt.Question) (int, error) {
	return func(q prompt.Question) (int, error) {
		return slices.IndexFunc(q.Choices, func(c prompt.Choice) bool { return c.Label == label }), nil
	}
}

func leave(prompt.Question) (int, error) { return 0, prompt.ErrCanceled }

func TestValuesFirstRunQuestions(t *testing.T) {
	const notice = "Link demo (common) to an Infisical project.\n"
	signedOut := func(s *syncSource) {
		s.signIn = &valuesync.Failure{Code: valuesync.LoginRequired, Reason: valuesync.SignedOut, Program: "infisical", Fix: []string{"infisical", "login"}}
	}
	expired := func(s *syncSource) {
		signedOut(s)
		s.signIn.(*valuesync.Failure).Reason = valuesync.SessionExpired
		s.logins = &valuesync.Failure{Code: valuesync.LoginRequired, Reason: valuesync.LoginNotCompleted, Program: "infisical", Fix: []string{"infisical", "login"}}
	}
	none := func(s *syncSource) { s.projects = nil }
	twice := func(s *syncSource) {
		s.projects = append(s.projects, valuesync.Project{ID: "id-2", Slug: "other-2", Name: "devtools-test", Envs: []string{"dev"}})
	}
	for name, tc := range map[string]struct {
		args   string
		setup  func(*syncSource)
		choose []func(prompt.Question) (int, error)
		asked  []string
		exit   int
		shown  []string // parts of the output
		linked string   // project and environment
	}{
		"sign in and choose": {"pull infisical", signedOut, []func(prompt.Question) (int, error){pick("devtools-test"), pick("staging")},
			[]string{notice + "Project: devtools-test", "Environment: dev, staging, prod"}, 0,
			[]string{"Infisical is not signed in. Starting infisical login.\n(infisical login)\n\n", "Remote       devtools-test / staging (newly linked)"}, "devtools-test-2p-dg staging"},
		"sign-in left": {"push infisical", expired, nil, nil, 3,
			[]string{"The Infisical sign-in has expired. Starting infisical login.\n", "Error: The Infisical sign-in was not completed.", "  infisical login"}, ""},
		"sign-in without effect": {"pull infisical", func(s *syncSource) { signedOut(s); s.stays = true }, nil, nil, 3,
			[]string{"(infisical login)\n\n", "Error: The Infisical sign-in was not completed."}, ""},
		"project left": {"pull infisical", nil, []func(prompt.Question) (int, error){leave},
			[]string{notice + "Project: devtools-test"}, 130, []string{"Error: No project was selected. Nothing was changed.\n\nProfile      demo\nEnvironment  common\n"}, ""},
		"environment left": {"pull infisical", nil, []func(prompt.Question) (int, error){pick("devtools-test"), leave},
			[]string{notice + "Project: devtools-test", "Environment: dev, staging, prod"}, 130, []string{"Error: No environment was selected. Nothing was changed."}, ""},
		"only the environment": {"push infisical --remote-project id-1", nil, []func(prompt.Question) (int, error){pick("prod")},
			[]string{notice + "Environment: dev, staging, prod"}, 0, []string{"devtools-test / prod (newly linked)"}, "devtools-test-2p-dg prod"},
		"only the project": {"pull infisical --remote-env dev", twice, []func(prompt.Question) (int, error){pick("devtools-test (other-2)")},
			[]string{notice + "Project: devtools-test (devtools-test-2p-dg), devtools-test (other-2)"}, 0, nil, "other-2 dev"},
		"wrong project": {"pull infisical --remote-project typo --remote-env dev", nil, nil, nil, 3, []string{"has no such project or environment"}, ""},
		"preview": {"pull infisical --dry-run", nil, []func(prompt.Question) (int, error){pick("devtools-test"), pick("dev")},
			[]string{notice + "Project: devtools-test", "Environment: dev, staging, prod"}, 0, []string{"values pull infisical --remote-project devtools-test-2p-dg --remote-env dev"}, ""},
		"new project": {"push infisical", none, []func(prompt.Question) (int, error){pick(newProjectChoice), pick("prod")},
			[]string{notice + "Project: " + newProjectChoice, "New project name [demo]: ", "Environment: dev, prod"}, 0, []string{"demo / prod (newly linked)"}, "demo-x1 prod"},
		"new project, environment left": {"push infisical", none, []func(prompt.Question) (int, error){pick(newProjectChoice), leave},
			[]string{notice + "Project: " + newProjectChoice, "New project name [demo]: ", "Environment: dev, prod"}, 130, []string{"The new project stays in Infisical."}, ""},
		"new project refused": {"push infisical", func(s *syncSource) {
			s.creates = &valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.NotCreated}
		}, []func(prompt.Question) (int, error){pick(newProjectChoice)}, []string{notice + "Project: devtools-test, " + newProjectChoice, "New project name [demo]: "}, 3,
			[]string{"Error: Infisical did not create the project.", "  infisical secrets-manager projects create --name demo"}, ""},
		"nothing to pull":    {"pull infisical", none, nil, nil, 3, []string{"no projects, so there is nothing to pull"}, ""},
		"nothing to preview": {"push infisical --dry-run", none, nil, nil, 3, []string{"Create a project, then run this command again."}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			app, source := syncApp(t)
			source.set("A", "1")
			if tc.setup != nil {
				tc.setup(source)
			}
			if tc.args != "pull infisical --dry-run" {
				setSecret(t, app, "B", "1")
			}
			asked := answers(t, "", tc.choose...)
			code, out, diagnostic := invoke(t, app, "", append([]string{"--format", "text", "values"}, strings.Fields(tc.args)...)...)
			if code != tc.exit || !slices.Equal(*asked, tc.asked) && len(tc.asked)+len(*asked) > 0 {
				t.Errorf("exit %d, asked %q\n%s%s", code, *asked, out, diagnostic)
			}
			for _, part := range tc.shown {
				if !strings.Contains(diagnostic+out, part) {
					t.Errorf("lacks %q:\n%s%s", part, diagnostic, out)
				}
			}
			terminalStreams = func(IO) bool { return false }
			linked := ""
			for _, item := range outputData(t, app, []string{"values", "status"})["items"].([]any) {
				remote := item.(map[string]any)["remote"].(map[string]any)
				linked = remote["project"].(string) + " " + remote["env"].(string)
			}
			if linked != tc.linked {
				t.Errorf("linked to %q, want %q", linked, tc.linked)
			}
		})
	}
	t.Run("a sign-in does not help", func(t *testing.T) {
		app, source := syncApp(t)
		source.signIn = &valuesync.Failure{Code: valuesync.CLIMissing, Reason: valuesync.CommandNotFound, Program: "infisical", Required: "0.46.4", Help: "https://example.invalid"}
		answers(t, "")
		if code, _, diagnostic := invoke(t, app, "", "--format", "text", "values", "pull", "infisical"); code != 3 || strings.Contains(diagnostic, "infisical login") {
			t.Errorf("exit %d\n%s", code, diagnostic)
		}
	})
	t.Run("nobody to ask", func(t *testing.T) {
		app, _ := syncApp(t)
		asked := answers(t, "")
		t.Setenv("CI", "true")
		if code, _, diagnostic := invoke(t, app, "", "--format", "text", "values", "pull", "infisical"); code != 3 || len(*asked) != 0 || !strings.Contains(diagnostic, "Requires: remote-project, remote-env.") {
			t.Errorf("exit %d, asked %q\n%s", code, *asked, diagnostic)
		}
	})
}
