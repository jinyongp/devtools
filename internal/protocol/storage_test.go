package protocol

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/storageerr"
)

func TestStorageDetailsPreserveOwnerAndExistingDetails(t *testing.T) {
	input := NewError("io_error", "Private storage unavailable.", 1, map[string]any{"remedies": []string{"inspect"}})
	got := WithStorageDetails(input, "services", "read", "process_store", nil)
	if got.Code != input.Code || got.ExitCode != input.ExitCode || got.Details["remedies"] == nil || input.Details["domain"] != nil {
		t.Fatal("owner contract changed or input mutated", got)
	}
	for _, tc := range []struct {
		cause error
		code  string
		exit  int
	}{{context.Canceled, "canceled", 130}, {context.DeadlineExceeded, "deadline_exceeded", 3}} {
		got := WithStorageDetails(input, "services", "lock", "process_store", tc.cause)
		if got.Code != tc.code || got.ExitCode != tc.exit {
			t.Fatal(got)
		}
	}
}

func TestNestedStorageFailureSurvivesDomainTranslation(t *testing.T) {
	inner := WithStorageDetails(NewError("io_error", "Process storage failed.", 1, nil), "services", "create_directory", "data_root", nil)
	inner.Details["reason"] = "access_denied"
	inner.Details["os_error"] = uint64(5)
	outer := WithStorageDetails(NewError("storage_error", "Backup failed.", 1, nil), "backup", "snapshot", "backup_store", inner)
	if outer.Code != "storage_error" || outer.Details["operation"] != "create_directory" || outer.Details["os_error"] != uint64(5) {
		t.Fatal(outer)
	}
	deadline := NewError("deadline_exceeded", "Elapsed.", 3, nil)
	if got := WithStorageDetails(outer, "backup", "snapshot", "backup_store", deadline); got != deadline {
		t.Fatal(got)
	}
}

// Text output shows neither the reason code nor the OS error, so the message
// and the next step have to say what a person must clear.
func TestStorageFailureNamesItsCauseAndNextStep(t *testing.T) {
	refuse := func(reason string) error {
		return &storageerr.Error{Operation: "write_file", Resource: "private_file", Reason: reason, Cause: errors.New("SECRET-PATH")}
	}
	for _, tc := range []struct {
		reason, resource, message string
		argv                      []string
		next                      string
	}{
		{"disk_full", "task_store", "Cannot save. The disk is full.", nil, "Free some disk space"},
		{"disk_full", "archive_output", "Cannot save. The disk is full.", nil, "Free some disk space"},
		{"sharing_violation", "task_store", "Cannot save. Another program is using the file.", nil, "Close the program"},
		{"read_only", "task_store", "Cannot save. The location is read-only.", []string{"devtools", "doctor", "--storage"}, "where devtools keeps its data"},
		{"access_denied", "task_store", "Cannot save. Access was denied.", []string{"devtools", "doctor", "--storage"}, "where devtools keeps its data"},
		{"access_denied", "archive_output", "Cannot save. Access was denied.", nil, "Allow access"},
		{"read_only", "configuration", "Cannot save. The location is read-only.", nil, "Choose a writable location"},
		{"path_too_long", "task_store", "Cannot save. The path is too long.", nil, "Choose a shorter path"},
	} {
		first := WithStorageDetails(NewError("storage_error", "Cannot save.", 3, nil), "tasks", "write", tc.resource, refuse(tc.reason))
		// A second boundary translates the same failure without repeating it.
		for _, got := range []*Error{first, WithStorageDetails(first, "tasks", "write", tc.resource, first)} {
			remedies, _ := got.Details["remedies"].([]Remedy)
			if got.Message != tc.message || got.Details["retry"] != "after_dependency_change" || len(remedies) != 1 || !slices.Equal(remedies[0].Argv, tc.argv) || !strings.Contains(remedies[0].Message, tc.next) {
				t.Errorf("%s %s = %q %v", tc.reason, tc.resource, got.Message, got.Details)
			}
		}
	}

	known := []Remedy{{Message: "Known."}}
	got := WithStorageDetails(NewError("storage_error", "Cannot save.", 1, map[string]any{"remedies": known, "retry": "inspect_first"}), "tasks", "write", "task_store", refuse("disk_full"))
	if remedies := got.Details["remedies"].([]Remedy); remedies[0].Message != "Known." || got.Details["retry"] != "inspect_first" {
		t.Fatal("the owner's guidance was replaced", got.Details)
	}
	for _, reason := range []string{"unknown", "invalid_storage"} {
		if got := WithStorageDetails(NewError("storage_error", "Cannot save.", 1, nil), "tasks", "write", "task_store", refuse(reason)); got.Message != "Cannot save." || got.Details["remedies"] != nil {
			t.Fatal("an unclassified failure claimed a cause", got.Message, got.Details)
		}
	}
	if got := InputError("read", "input", refuse("access_denied")); strings.Contains(got.Message, "Access was denied") {
		t.Fatal(got.Message)
	}
}
