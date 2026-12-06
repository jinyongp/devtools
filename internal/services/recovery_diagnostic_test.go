package services

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestDiagnoseInstalledRecovery(t *testing.T) {
	execution := os.Getenv("DEVTOOLS_TEST_RECOVERY_EXECUTION")
	if execution == "" {
		t.Skip("installed scenario did not supply an execution")
	}
	data := os.Getenv("DEVTOOLS_TEST_RECOVERY_DATA")
	if !validID(execution) || !filepath.IsAbs(data) {
		t.Fatal("invalid installed fixture")
	}
	ctx := context.Background()
	store := Store{Data: data}
	record, failure := store.readContext(ctx, execution)
	if failure != nil {
		t.Fatalf("read execution: %v", failure)
	}
	marker, found, failure := store.readLaunchMarker(execution)
	if failure != nil || !found {
		t.Fatalf("read launch marker: %+v, %t, %v", marker, found, failure)
	}
	available, failure := store.supervisorLost(ctx, record, false)
	if failure != nil || !available {
		t.Fatalf("verify released lease: %t, %v", available, failure)
	}
	targets, err := store.recoveryTargets(ctx, record)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		t.Logf("verified %s with %d live group members", target.file, len(target.scope.Members))
	}
}
