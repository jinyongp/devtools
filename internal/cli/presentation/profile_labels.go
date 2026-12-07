package presentation

import (
	"strings"

	"github.com/jinyongp/devtools/internal/network"
)

// Resolve names on the decoded text view. The envelope, recovery identities and
// executable guidance still carry the original values.
func projectProfileLabels(command string, e envelope, name func(string) string) {
	if name == nil || command == "profile rename" || strings.HasPrefix(command, "config ") {
		return
	}
	if e.ok {
		// These commands report configuration or backup contents as recorded.
		if command == "init" || command == "backup create" || command == "backup inspect" {
			return
		}
	}
	projectProfileMetadata(e.value, name)
	if !e.ok {
		return
	}
	data, _ := e.value.(map[string]any)
	item, _ := data["item"].(map[string]any)
	switch command {
	case "diagnostics":
		projectProfileMetadata(data["profiles"], name)
	case "backup restore":
		projectProfileMetadata(data["targets"], name)
	case "proxy hosts status":
		changes, _ := item["changes"].([]any)
		for _, value := range changes {
			row, _ := value.(map[string]any)
			if owner, ok := row["owner"].(string); ok {
				row["owner"] = hostsOwnerLabel(owner, name)
			}
		}
	case "proxy teardown":
		owners, _ := item["hosts_owners"].([]any)
		for i, value := range owners {
			if owner, ok := value.(string); ok {
				owners[i] = hostsOwnerLabel(owner, name)
			}
		}
	}
}

func projectProfileMetadata(value any, name func(string) string) {
	switch value := value.(type) {
	case map[string]any:
		for _, field := range []string{"profile", "owner_profile"} {
			if profile, ok := value[field].(string); ok && profile != "" {
				value[field] = name(profile)
			}
		}
		// Follow public metadata containers only. User payloads, paths, source
		// names and action arguments are opaque to this projection.
		for _, field := range []string{
			"item", "items", "selection", "scope", "target", "route_ref", "routes", "exposures",
			"network", "observations", "owner", "allocation", "condition", "diagnostic", "diagnostics", "archives", "retention",
			"details", "facts", "hosts", "causes", "report", "checks", "commands", "issues",
		} {
			projectProfileMetadata(value[field], name)
		}
	case []any:
		for _, row := range value {
			projectProfileMetadata(row, name)
		}
	}
}

func hostsOwnerLabel(owner string, name func(string) string) string {
	parts := strings.Split(owner, "/")
	if (len(parts) == 4 || len(parts) == 5) && parts[0] == "project" {
		ref := network.RouteRef{Scope: "project", Profile: parts[1], InstanceID: parts[2], Proxy: parts[3]}
		if ref.Valid() {
			parts[1] = name(ref.Profile)
			return strings.Join(parts, "/")
		}
	}
	return owner
}
