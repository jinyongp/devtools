package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/proxy"
)

// proxyErrorActionLimit keeps the guidance above the table on one screen.
const proxyErrorActionLimit = 3

func (a *App) registerProxyErrors() {
	c := Command{Name: "proxy errors", Description: "Show the upstream failures the proxy recorded since it started, for the selected listener; omission selects default. Unavailable diagnostics do not mean that no request failed.", Options: []Option{{Name: "listener", Pattern: project.ProfilePattern, Description: "Registered listener name."}, {Name: "all", Boolean: true, Description: "Select all listeners."}}, Output: proxyErrorsSchema()}
	c.Options[0].Completion = completeListener
	c.Run = func(ctx context.Context, _ IO, r Request) (any, *protocol.Error) {
		m, e := a.proxyStore()
		if e != nil {
			return nil, e
		}
		if r.Options["all"] == "true" && r.Options["listener"] != "" {
			return nil, argumentError("--all excludes --listener.", "")
		}
		report, e := m.UpstreamErrors(ctx, r.Options["listener"], r.Options["all"] == "true")
		if e != nil {
			return nil, e
		}
		return map[string]any{"available": report.Available, "started_at": report.StartedAt, "written_at": report.WrittenAt, "dropped": report.Dropped, "items": report.Items, "other_listener_failures": report.OtherFailures, "next_actions": proxyErrorActions(report, r.Invocation)}, nil
	}
	a.commands = append(a.commands, c)
}

// proxyErrorActions names the next step for the most recently blocked routes.
func proxyErrorActions(report proxy.UpstreamReport, invocation protocol.InvocationContext) []protocol.Remedy {
	actions := []protocol.Remedy{}
	add := func(argv []string, message string) {
		actions = append(actions, protocol.LocalAction(argv, nil, message, "read").Remedy(invocation))
	}
	if !report.Available {
		add([]string{"devtools", "proxy", "status", "--all"}, "This does not mean that no request failed. Check that the proxy is running; one started by an older devtools version records nothing until it is restarted. Then reproduce the request.")
		return actions
	}
	seen := map[string]bool{}
	for _, item := range report.Items {
		identity := fmt.Sprintf("%s:%d", item.Route, item.Port)
		if !item.IsFailure || seen[identity] || len(seen) == proxyErrorActionLimit {
			continue
		}
		seen[identity] = true
		label := item.Route
		if item.Host != nil {
			label = *item.Host
		}
		description, advice := proxy.UpstreamAdvice(item.Category)
		message := fmt.Sprintf("%s (backend port %d): %s %s", label, item.Port, description, advice)
		if item.Category == proxy.UpstreamConnectionRefused && strings.HasPrefix(item.Route, "project/") {
			message += " For a project server, run devtools run --proxy <command> from the project directory."
		}
		add([]string{}, message)
	}
	if len(seen) == 0 && report.OtherFailures > 0 {
		add([]string{"devtools", "proxy", "errors", "--all"}, fmt.Sprintf("Other listeners recorded %d failed requests.", report.OtherFailures))
	}
	return actions
}

func proxyErrorsSchema() map[string]any {
	count := map[string]any{"type": "integer", "minimum": 0}
	nullable := map[string]any{"type": []string{"string", "null"}}
	episode := object(map[string]any{"start": stringSchema(), "end": stringSchema(), "count": count}, "start", "end", "count")
	item := object(map[string]any{
		"pool": map[string]any{"enum": []string{proxy.UpstreamPoolListener, proxy.UpstreamPoolExposure, proxy.UpstreamPoolLegacy}}, "listener_id": stringSchema(), "exposure_id": stringSchema(),
		"route": stringSchema(), "host": nullable, "proxy": nullable, "listener": nullable, "port": count,
		"category": stringSchema(), "phase": stringSchema(), "status": count, "failure": boolSchema(),
		"count": count, "first_seen": stringSchema(), "last_seen": stringSchema(), "last_elapsed": stringSchema(),
		"last_method": map[string]any{"enum": []string{"safe", "unsafe"}}, "last_attempts": count, "last_wait": stringSchema(), "last_family": map[string]any{"enum": []string{"ipv4", "ipv6"}}, "episodes": arraySchema(episode),
	}, "pool", "route", "host", "proxy", "listener", "port", "category", "failure", "count", "first_seen", "last_seen", "last_elapsed", "last_method", "episodes")
	return object(map[string]any{
		"available": boolSchema(), "started_at": nullable, "written_at": nullable, "dropped": count,
		"items":                   map[string]any{"type": []string{"array", "null"}, "items": item},
		"other_listener_failures": count, "next_actions": arraySchema(remedySchema()),
	}, "available", "started_at", "written_at", "dropped", "items", "other_listener_failures", "next_actions")
}
