package presentation

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/cliui"
)

func TestProxyInventoryRetainsEveryRouteWithoutRecordExpansion(t *testing.T) {
	var items []any
	for i := 0; i < 3; i++ {
		items = append(items, map[string]any{"kind": "instance", "profile": "app-0", "directory": fmt.Sprintf("/missing/worktree-%d", i), "status": "location_missing"})
	}
	items = append(items,
		map[string]any{"kind": "instance", "profile": "app-1", "directory": "/work/bad-config", "status": "config_invalid"},
		map[string]any{"kind": "route", "scope": "global", "host": "shared.localhost", "target_port": 3030, "status": "ready", "profile": "", "directory": ""},
	)
	for i := 0; i < 20; i++ {
		state := "ready"
		if i >= 13 && i < 19 {
			state = "activation_required"
		}
		if i == 19 {
			state = "alias_missing"
		}
		items = append(items, map[string]any{"kind": "route", "host": fmt.Sprintf("service-%02d.localhost", i), "profile": fmt.Sprintf("app-%d", i%3), "directory": fmt.Sprintf("/work/app-%d", i%3), "target_port": 3000 + i, "listener": "local-https", "status": state, "proxy": fmt.Sprintf("service-%02d", i), "alias": nil, "host_policy": map[string]any{"mode": "rewrite"}})
	}
	items = append(items, map[string]any{"kind": "route", "host": "web.example.test", "target_port": 3031, "profile": "app-0", "directory": "/work/app-0", "status": "activation_required", "dns_issue": "hosts_mapping_missing"})
	doc := publicDocumentWithContext(t, "proxy list", map[string]any{
		"items": items,
		"selection": map[string]any{
			"scope":   map[string]any{"kind": "project", "all_profiles": true},
			"filters": map[string]any{"sort": "name", "order": "asc"},
		},
		"page":        map[string]any{"count": len(items), "has_more": true},
		"next_cursor": "test-cursor",
	}, DisplayContext{SortPaths: map[string]string{"name": "host"}})
	for _, width := range []int{40, 80, 120} {
		out, err := cliui.Render(doc, cliui.Options{Width: width})
		if err != nil {
			t.Fatal(err)
		}
		s := string(out)
		if strings.Count(s, "\n") > 55 || strings.Contains(s, "Item ") || strings.Contains(s, "host_policy") || strings.Contains(s, "null") {
			t.Fatal(width, s)
		}
		for i := 0; i < 20; i++ {
			if strings.Count(s, fmt.Sprintf("service-%02d.localhost", i)) != 1 || !strings.Contains(s, fmt.Sprint(3000+i)) {
				t.Fatal("route lost or duplicated", s)
			}
		}
		for i := 0; i < 3; i++ {
			if strings.Count(s, fmt.Sprintf("/missing/worktree-%d", i)) != 1 {
				t.Fatal("missing location lost", s)
			}
		}
		if !strings.Contains(s, "Needs activation") || !strings.Contains(s, "Alias missing") || strings.Count(s, "Missing locations") != 1 {
			t.Fatal(s)
		}
		for _, want := range []string{"Project proxies", "Global proxies", "Profile ↑", "Host / Route ↑", "Location issues", "Invalid configuration", "/work/bad-config", "Hosts mapping missing", "22 routes on this page (14 ready, 7 need activation, 1 alias missing).", "test-cursor"} {
			if !strings.Contains(s, want) {
				t.Errorf("width %d: missing %q in\n%s", width, want, s)
			}
		}
		for _, unwanted := range []string{`""`, "route:", "Optional columns omitted.", "Showing ", "Kind ", "Sort ", "Order ", "More results are available."} {
			if strings.Contains(s, unwanted) {
				t.Errorf("width %d: unexpected %q in\n%s", width, unwanted, s)
			}
		}
		projects, global, found := strings.Cut(s, "Global proxies\n")
		if !found {
			t.Fatal("missing global section", s)
		}
		global, _, _ = strings.Cut(global, "Missing locations")
		if strings.Contains(projects, "shared.localhost") || !strings.Contains(global, "shared.localhost") || strings.Contains(global, "Directory") || strings.Contains(global, "Profile") {
			t.Error("project and global scopes were mixed", s)
		}
		if !(strings.Index(projects, "service-00.localhost") < strings.Index(projects, "service-03.localhost") &&
			strings.Index(projects, "web.example.test") < strings.Index(projects, "service-01.localhost") &&
			strings.Index(projects, "service-01.localhost") < strings.Index(projects, "service-02.localhost")) {
			t.Error("profile and host order", s)
		}
		if strings.Count(s, "22 routes on this page") != 1 || strings.Index(s, "shared.localhost") > strings.Index(s, "/missing/worktree-0") {
			t.Error("route summary and location order", s)
		}
	}
}

func TestProcessInventorySeparatesStateAndReadiness(t *testing.T) {
	id := "11111111-1111-4111-8111-111111111111"
	doc := publicDocument(t, "process list", map[string]any{"items": []any{map[string]any{"command": "web", "state": "running", "id": id, "profile": "app", "directory": "/work/app", "ready_configured": false, "readiness": nil}}})
	out, err := cliui.Render(doc, cliui.Options{Width: 40})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(out), id) != 1 || !strings.Contains(string(out), "Running") || !strings.Contains(string(out), "Not configured") || strings.Count(string(out), "\n") > 10 {
		t.Fatal(string(out))
	}
}

func TestProcessInventoryShowsStoppingAndCommonEnvironment(t *testing.T) {
	data := map[string]any{
		"items": []any{map[string]any{"command": "web", "mode": "managed", "state": "stopping", "current_state": "stopping", "id": "service-id"}},
		"selection": map[string]any{
			"view":    "current",
			"filters": map[string]any{"filters": map[string]any{"env": []string{""}}},
		},
	}
	out := renderFixed(t, "process list", data)
	if !strings.Contains(out, "Stopping") || !strings.Contains(out, "Environment  common") || strings.Contains(out, "Unrecognized") {
		t.Fatal(out)
	}
}
