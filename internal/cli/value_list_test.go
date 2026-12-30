package cli

import (
	"reflect"
	"strings"
	"testing"
)

func TestValuesListShowsVariablesAndSecretsWithoutValues(t *testing.T) {
	app, _ := syncApp(t)
	for _, words := range [][]string{
		{"env", "create", "staging"},
		{"var", "set", "API_URL", "--value", canarySyncValue},
		{"var", "set", "API_URL", "--value", canarySyncValue, "--env", "staging"},
		{"var", "set", "REGION", "--value", canarySyncValue, "--env", "staging"},
	} {
		if code, _, diagnostic := invoke(t, app, "", words...); code != 0 {
			t.Fatal(words, diagnostic)
		}
	}
	setSecret(t, app, "API_TOKEN", canarySyncValue)
	screen := func(name, want string, args ...string) {
		t.Helper()
		got := syncText(t, app, 0, append([]string{"values", "list"}, args...)...)
		head, table, found := strings.Cut(got, "\n\nKind")
		if !found || !strings.HasPrefix(strings.TrimSpace(head), "Values for demo") {
			t.Fatal(name, got)
		}
		wantScreen(t, name, "\nKind"+table, want)
	}
	screen("common values", `
Kind      Key ↑      Source  Overrides
secret    API_TOKEN  common  No
variable  API_URL    common  No

2 results.`)
	screen("an environment with inherited values", `
Kind      Key ↑      Source  Overrides
secret    API_TOKEN  common  No
variable  API_URL    env     Yes
variable  REGION     env     No

3 results.`, "--env", "staging")

	// Together the two single-kind lists hold the same rows.
	if code, _, diagnostic := invoke(t, app, "", "vault", "lock"); code != 0 {
		t.Fatal(diagnostic)
	}
	for _, scope := range [][]string{nil, {"--env", "staging"}} {
		rows := func(group string) map[string]any {
			out := map[string]any{}
			for _, item := range outputData(t, app, append([]string{group, "list"}, scope...))["items"].([]any) {
				out[item.(map[string]any)["key"].(string)] = item
			}
			return out
		}
		both, want := rows("values"), rows("variable")
		for key, item := range rows("secret") {
			want[key] = item
		}
		if len(want) < 2 || !reflect.DeepEqual(both, want) {
			t.Fatal(scope, both, want)
		}
	}
	code, _, diagnostic := invoke(t, app, "", "values", "list", "--env", "missing")
	if code != 3 || !strings.Contains(diagnostic, `"code":"env_not_found"`) {
		t.Fatal(code, diagnostic)
	}
}
