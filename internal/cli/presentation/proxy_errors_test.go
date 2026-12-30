package presentation

import (
	"strings"
	"testing"
)

func TestProxyErrorsShowsBlockedRouteAndNextStepFirst(t *testing.T) {
	data := map[string]any{
		"available": true, "started_at": "2026-12-13T08:00:00Z", "written_at": "2026-12-13T08:05:00Z", "dropped": 0,
		"items": []any{
			map[string]any{"host": "app.localhost", "route": "project/p/i/app", "port": 3000, "listener": "default", "category": "unexpected_eof", "failure": true, "count": 3, "last_seen": "2026-12-13T08:04:00Z"},
			map[string]any{"host": nil, "route": "global/removed", "port": 4000, "listener": nil, "category": "backend_status", "status": 502, "failure": false, "count": 9, "last_seen": "2026-12-13T08:03:00Z"},
		},
		"next_actions": []any{map[string]any{"state": "manual", "effect": "read", "argv": []any{}, "required_inputs": []any{}, "message": "app.localhost (backend port 3000): check the server logs."}},
	}
	out := renderFixed(t, "proxy errors", data)
	next, table := strings.Index(out, "Next: app.localhost"), strings.Index(out, "Unexpected EOF")
	if !strings.Contains(out, "1 route had failed requests") || next < 0 || table < next {
		t.Fatal(out)
	}
	for _, want := range []string{"Server returned 502", "global/removed", "2026-12-13 17:00:00+09:00", "2026-12-13 17:05:00+09:00"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q: %s", want, out)
		}
	}
	if strings.Contains(out, "size limit") {
		t.Error("reported dropped events that did not happen", out)
	}
	t.Log("\n" + out)

	data["items"], data["next_actions"] = []any{}, []any{}
	if out := renderFixed(t, "proxy errors", data); !strings.Contains(out, "No proxy failures recorded.") || strings.Contains(out, "unavailable") {
		t.Fatal(out)
	}
	data["other_listener_failures"] = 2
	if out := renderFixed(t, "proxy errors", data); !strings.Contains(out, "No proxy failures recorded on this listener.") {
		t.Fatal(out)
	}
}
