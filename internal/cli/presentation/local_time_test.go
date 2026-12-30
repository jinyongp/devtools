package presentation

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/cliui"
)

func TestMain(m *testing.M) {
	time.Local = time.FixedZone("", 9*60*60)
	os.Exit(m.Run())
}

func TestTextShowsLocalTimes(t *testing.T) {
	const recorded, shown = "2026-12-30T19:53:23.453316072Z", "2026-12-31 04:53:23+09:00"
	row := func(state string, ended any) map[string]any {
		return map[string]any{"id": "id-" + state, "execution_id": "id-" + state, "command": "serve", "state": state, "created_at": recorded, "ended_at": ended}
	}
	out := renderFixed(t, "process list", map[string]any{
		"items": []any{row("exited", "2026-12-31T00:00:00+01:00"), row("running", nil)}, "next_cursor": nil,
		"selection": map[string]any{"view": "history", "filters": map[string]any{"time_field": "created", "since": recorded}},
	})
	for _, want := range []string{"2026-12-31 08:00:00+09:00", "Not ended", "Since       " + shown} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out, shown) != 3 || strings.Contains(out, "T19:53") {
		t.Errorf("times are not local:\n%s", out)
	}

	// Values and configuration can look like a time, and belong to the user.
	for command, data := range map[string]map[string]any{
		"command env":    {"env": map[string]any{"built_at": recorded}, "env_keys": []any{"built_at"}, "pending": []any{}},
		"config inspect": {"config_path": "/work/devtools.toml", "document": map[string]any{"released_at": recorded}},
		"variable get":   {"profile": "demo", "value": recorded, "metadata": map[string]any{}, "integrity_verified": true},
	} {
		if out := renderFixed(t, command, data); !strings.Contains(out, recorded) {
			t.Errorf("%s changed a value of the user:\n%s", command, out)
		}
	}

	// A record that is not a time stays as it is, and so does the public output.
	public := []byte(`{"schema_version":1,"ok":false,"error":{"code":"x","message":"Failed.","details":{"facts":{"checked_at":"never","started_at":"` + recorded + `"}}}}`)
	before := string(public)
	document, err := BuildGeneric(public)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cliui.Render(document, cliui.Options{}); err != nil || string(public) != before {
		t.Errorf("the public output changed: %s, %v", public, err)
	}
}

func TestTimeFields(t *testing.T) {
	for _, name := range strings.Fields("time since until expires earliest_expiry not_after first_seen last_seen last_changed created_at idle_expires_at") {
		if !isTimeField(name) {
			t.Errorf("%s is a time", name)
		}
	}
	for _, name := range strings.Fields("time_field value name ended last_elapsed created summary") {
		if isTimeField(name) {
			t.Errorf("%s is not a time", name)
		}
	}
}
