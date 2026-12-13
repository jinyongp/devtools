package cli

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/protocol"
	proxyapi "github.com/jinyongp/devtools/internal/proxy"
)

func TestProxyErrorsReportsUnavailableDiagnostics(t *testing.T) {
	f := newRecordsFixture(t)
	result := f.run("proxy", "errors")
	if result["available"] != false || result["items"] != nil {
		t.Fatalf("result = %+v", result)
	}
	if got := commands(t, result["next_actions"]); len(got) != 1 || !strings.HasSuffix(got[0], "proxy status --all") {
		t.Fatalf("actions = %v", got)
	}
	text := f.text("proxy", "errors", "--all")
	if !strings.Contains(text, "Diagnostics unavailable") || !strings.Contains(text, "does not mean that no request failed") || strings.Contains(text, "No proxy failures") {
		t.Fatal(text)
	}
	for _, args := range [][]string{{"--all", "--listener", "default"}, {"--listener", "missing"}} {
		if code, out, diagnostic := invoke(t, f.app, "", append([]string{"proxy", "errors"}, args...)...); code == 0 {
			t.Fatal(args, out, diagnostic)
		}
	}
}

func TestProxyErrorActionsNameEachBlockedRouteOnce(t *testing.T) {
	host := "app.localhost"
	item := func(route, category string, port int) proxyapi.UpstreamRecord {
		entry := proxyapi.UpstreamEntry{UpstreamKey: proxyapi.UpstreamKey{Route: route, Port: port, Category: category}, LastSeen: time.Now()}
		return proxyapi.UpstreamRecord{UpstreamEntry: entry, IsFailure: entry.Failure()}
	}
	refused := item("project/p/i/app", proxyapi.UpstreamConnectionRefused, 3000)
	refused.Host = &host
	report := proxyapi.UpstreamReport{Available: true, Items: []proxyapi.UpstreamRecord{refused, item("project/p/i/app", proxyapi.UpstreamConnectionReset, 3000)}}
	for index := range 4 {
		report.Items = append(report.Items, item(fmt.Sprintf("global/%d", index), proxyapi.UpstreamUnexpectedEOF, 4000))
	}
	actions := proxyErrorActions(report, protocol.InvocationContext{})
	if len(actions) != proxyErrorActionLimit {
		t.Fatalf("actions = %+v", actions)
	}
	for _, want := range []string{host, "backend port 3000", "Start it", "devtools run --proxy <command>"} {
		if !strings.Contains(actions[0].Message, want) {
			t.Errorf("missing %q in %q", want, actions[0].Message)
		}
	}
	if strings.Contains(actions[1].Message, "devtools run") {
		t.Errorf("project command offered for a global route: %q", actions[1].Message)
	}

	quiet := proxyapi.UpstreamReport{Available: true, Items: []proxyapi.UpstreamRecord{item("global/a", proxyapi.UpstreamBackendStatus, 4000)}}
	if actions := proxyErrorActions(quiet, protocol.InvocationContext{}); len(actions) != 0 {
		t.Fatalf("actions = %+v", actions)
	}
	quiet.OtherFailures = 3
	actions = proxyErrorActions(quiet, protocol.InvocationContext{})
	if len(actions) != 1 || !slices.Equal(actions[0].Argv, []string{"devtools", "proxy", "errors", "--all"}) {
		t.Fatalf("actions = %+v", actions)
	}
}
