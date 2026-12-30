package cli

import (
	"context"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/dashboard"
	"github.com/jinyongp/devtools/internal/protocol"
)

func (a *App) registerDashboard() {
	for _, action := range []string{"start", "status", "stop"} {
		action := action
		name := "dashboard " + action
		aliases := []string{}
		if action == "start" {
			name = "dashboard"
			aliases = []string{"dashboard start"}
		}
		options := taskOptions()
		output := func() map[string]any {
			if action == "stop" {
				return object(map[string]any{"changed": map[string]any{"type": "boolean"}}, "changed")
			}
			fields := map[string]any{"running": map[string]any{"type": "boolean"}, "server_id": map[string]any{"type": []string{"string", "null"}}}
			if action == "start" {
				fields["url"] = stringSchema()
				fields["initial_profile"] = stringSchema()
				return changedItemOutput(fieldsSchema(fields))
			}
			return itemOutput(fieldsSchema(fields))
		}
		a.commands = append(a.commands, Command{Name: name, Aliases: aliases, Description: "Manage the local D3 Canvas dashboard and editing session.", Options: options, Output: output, Run: func(ctx context.Context, _ IO, r Request) (any, *protocol.Error) {
			dirs, e := a.currentPaths()
			if e != nil {
				return nil, argumentError("Cannot resolve user directories.", "")
			}
			dir, err := a.dataDirectory()
			if err != nil {
				return nil, err
			}
			profile := r.Options["profile"]
			if dockerMode() {
				return a.dockerDashboard(ctx, action, profile)
			}
			if action == "start" {
				p, err := a.resolveStoredProject(".", profile)
				if err == nil {
					profile = a.profileNamesForDisplay().Resolve(p.Profile).Name
				} else if profile != "" || err.Code != "project_not_found" {
					return nil, err
				}
			}
			result, err := dashboard.ManageWithRoot(ctx, action, dirs.Cache, filepath.Join(filepath.Dir(dir), "tasks"), profile, dirs.IsolatedRoot)
			if err != nil {
				return nil, err
			}
			if action == "stop" {
				return map[string]any{"changed": result["stopped"]}, nil
			}
			if action == "start" {
				// Starting also issues a fresh dashboard login link when reusing a server.
				return map[string]any{"item": result, "changed": true}, nil
			}
			return map[string]any{"item": result}, nil
		}})
	}
}
