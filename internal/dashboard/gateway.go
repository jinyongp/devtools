package dashboard

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/tasks"
)

const defaultCommand = "devtools dashboard"

// ServeGateway runs the dashboard inside the Docker mode gateway process.
// ready receives the handler for browser requests, which accepts only the
// address origin returns. The loopback listener stays for `dashboard` in the
// same container, which asks it for login links.
func ServeGateway(ctx context.Context, cache, data string, origin func() string, ready func(http.Handler), contracts Contracts) error {
	return serve(ctx, filepath.Join(cache, "dashboard"), data, nil, func(s *Server) error {
		ready(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/admin" {
				http.NotFound(w, r)
				return
			}
			s.serveOrigin(w, r, origin())
		}))
		return nil
	}, contracts)
}

// Link issues a one-time login link for address from the running dashboard.
// It reports false when none is running.
func Link(ctx context.Context, cache, address, profile string) (tasks.Object, bool) {
	var r Registry
	if tasks.ReadPrivate(filepath.Join(cache, "dashboard", "server.json"), &r) != nil {
		return nil, false
	}
	link, err := admin(ctx, r, "link")
	if err != nil {
		return nil, false
	}
	entry, _ := link["token"].(string)
	return tasks.Object{"running": true, "server_id": r.ID, "initial_profile": profile, "url": address + "/#" + url.Values{"token": {entry}, "profile": {profile}}.Encode()}, entry != ""
}
