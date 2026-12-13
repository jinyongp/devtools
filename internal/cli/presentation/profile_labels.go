package presentation

import (
	"strings"

	"github.com/jinyongp/devtools/internal/network"
)

// Resolve names on the decoded text view. The public envelope and recovery
// identities still carry the original values.
func projectProfileLabels(command string, e envelope, name func(string) string) {
	if name == nil || strings.HasPrefix(command, "config ") {
		return
	}
	if e.ok {
		// These commands report configuration or backup contents as recorded.
		if command == "backup create" || command == "backup inspect" {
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
	case "profile rename":
		delete(data, "previous_profile")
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
		if value["kind"] == "profile" {
			if profile, ok := value["name"].(string); ok && profile != "" {
				value["name"] = name(profile)
			}
		}
		projectProfileActions(value["remedies"], name)
		projectProfileActions(value["next_actions"], name)
		// Follow public metadata containers only. User payloads, paths, source
		// names and other action arguments are opaque to this projection.
		for _, field := range []string{
			"item", "items", "instance", "instances", "selection", "scope", "target", "route_ref", "routes", "route_details", "orphaned_routes", "exposures",
			"network", "observations", "owner", "allocation", "condition", "diagnostic", "diagnostics", "archives", "retention",
			"details", "facts", "hosts", "causes", "report", "checks", "commands", "issues", "records", "processes",
		} {
			projectProfileMetadata(value[field], name)
		}
	case []any:
		for _, row := range value {
			projectProfileMetadata(row, name)
		}
	}
}

func projectProfileActions(value any, name func(string) string) {
	rows, _ := value.([]any)
	for _, row := range rows {
		action, _ := row.(map[string]any)
		projectProfileActions(action["input_steps"], name)
		argv, _ := action["argv"].([]any)
		if len(argv) < 3 || argv[0] != "devtools" {
			continue
		}
		args := argv[1:]
		for len(args) > 0 {
			option, _ := args[0].(string)
			if len(args) >= 2 && (option == "--isolated-root" || option == "--format") {
				args = args[2:]
				continue
			}
			if strings.HasPrefix(option, "--isolated-root=") || strings.HasPrefix(option, "--format=") {
				args = args[1:]
				continue
			}
			break
		}
		if len(args) < 2 || args[0] == "config" || args[0] == "init" || (args[0] == "profile" && (args[1] == "import" || args[1] == "rename")) || (args[0] == "backup" && args[1] == "restore") {
			continue
		}
		if args[0] == "profile" && args[1] == "inspect" && len(args) == 3 {
			if profile, ok := args[2].(string); ok {
				args[2] = name(profile)
			}
		}
		for i := 1; i < len(args); i++ {
			option, _ := args[i].(string)
			if option == "--" {
				break
			}
			if strings.HasPrefix(option, "--profile=") {
				args[i] = "--profile=" + name(strings.TrimPrefix(option, "--profile="))
			}
			if option == "--profile" && i+1 < len(args) {
				i++
				if profile, ok := args[i].(string); ok {
					args[i] = name(profile)
				}
			}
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
