package protocol

import (
	"errors"
	"strings"

	"github.com/jinyongp/devtools/internal/storageerr"
)

// WithStorageDetails preserves the owner's code, exit status, and domain details.
// Low-level failures describe the original operation; absent OS errors stay absent.
func WithStorageDetails(e *Error, domain, operation, resource string, cause error) *Error {
	if contextError := ContextError(cause); contextError != nil {
		return contextError
	}
	var inner *Error
	if errors.As(cause, &inner) && (inner.Code == "canceled" || inner.Code == "deadline_exceeded") {
		return inner
	}
	copy := *e
	copy.Details = make(map[string]any, len(e.Details)+6)
	for key, value := range e.Details {
		copy.Details[key] = value
	}
	for key, value := range storageerr.Details(cause, domain, operation, resource) {
		copy.Details[key] = value
	}
	if copy.Details["phase"] == nil {
		copy.Details["phase"] = "prepare"
	}
	if inner != nil {
		for key, value := range storageerr.SafeDetails(inner.Details) {
			copy.Details[key] = value
		}
	}
	explainStorage(&copy, domain, resource)
	return &copy
}

// storageConditions are the failures a person has to clear outside devtools.
// The message names them, because text output shows no reason code.
var storageConditions = map[string]struct{ cause, next, inspect string }{
	"disk_full":         {"The disk is full.", "Free some disk space, then run this command again.", ""},
	"sharing_violation": {"Another program is using the file.", "Close the program that uses the file, then run this command again.", ""},
	"read_only":         {"The location is read-only.", "Choose a writable location, then run this command again.", "Find where devtools keeps its data, make it writable, then run the command again."},
	"access_denied":     {"Access was denied.", "Allow access to that location, then run this command again.", "Find where devtools keeps its data, allow access to it, then run the command again."},
	"path_too_long":     {"The path is too long.", "Choose a shorter path, then run this command again.", ""},
}

// explainStorage tells a person what stopped the operation and what to do. The
// domain and resource are the owner's, not the lower layer's: only the owner
// knows whether the location is the devtools data directory or a chosen file.
func explainStorage(e *Error, domain, resource string) {
	reason, _ := e.Details["reason"].(string)
	condition, known := storageConditions[reason]
	if !known || domain == "input" {
		return
	}
	if !strings.Contains(e.Message, condition.cause) {
		e.Message += " " + condition.cause
	}
	if e.Details["retry"] == nil {
		e.Details["retry"] = "after_dependency_change"
	}
	if e.Details["remedies"] != nil {
		return
	}
	switch resource {
	case "configuration", "cache_directory", "query_cache", "isolated_root", "user_directories", "installation":
		condition.inspect = ""
	default:
		if strings.HasSuffix(resource, "_output") {
			condition.inspect = ""
		}
	}
	remedy := Remedy{Relation: ManualAction, State: "manual", Argv: []string{}, RequiredInputs: []string{}, Effect: "system_write", Message: condition.next}
	if condition.inspect != "" {
		remedy = Remedy{Relation: SameStoreAction, Argv: []string{"devtools", "doctor", "--storage"}, RequiredInputs: []string{}, Effect: "read", Message: condition.inspect}
	}
	e.Details["remedies"] = []Remedy{remedy}
}

// WithStoragePreparation keeps query preparation separate from schema reads.
// Passive inspection observes the requirement without attempting any writes.
func WithStoragePreparation(e *Error, state string, passive bool) *Error {
	if e.Code == "canceled" || e.Code == "deadline_exceeded" {
		return e
	}
	copy := *e
	copy.Details = map[string]any{}
	for key, value := range e.Details {
		copy.Details[key] = value
	}
	copy.Message = "Storage initialization or recovery is required before this query can proceed."
	copy.Details["state"] = state
	copy.Details["effects"] = "unknown"
	if passive {
		copy.Details["effects"] = "none"
	}
	copy.Details["retry"] = "after_dependency_change"
	copy.Details["remedies"] = []Remedy{{Relation: SameStoreAction, Argv: []string{"devtools", "doctor", "--storage", "--fix"}, Effect: "value_write", RequiredInputs: []string{}, Message: "Prepare or recover the existing storage in a context with write access, then retry the query."}}
	return &copy
}
