//go:build !windows

package cli

import (
	"reflect"
	"strings"
	"testing"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/remoterun"
)

func TestExitStatus(t *testing.T) {
	for code, want := range map[int]int{0: 0, 1: 1, 130: 130, 255: 255, 0xc000013a: 130, 0xc0000005: 5, 256: 1, 0xffffffff: 255} {
		if got := exitStatus(code); got != want {
			t.Errorf("%#x: %d", code, got)
		}
	}
}

func TestFoldersThatTheHostCannotHold(t *testing.T) {
	r := &remoteRun{label: "test", command: execution.Command{Name: "test", Exec: []string{"go"}}, place: runPlace{name: "builder"}}
	paths := []string{"b/link", "link"}
	for reason, test := range map[string]struct {
		err     error
		message string
	}{
		"names": {&foldersync.NamesError{Paths: paths}, "builder cannot hold all of these names: b/link, link."},
		"links": {&foldersync.LinksError{Paths: paths}, "You cannot create links on builder, such as b/link."},
	} {
		failure := r.failure(test.err, remoterun.Result{})
		facts := failure.Details["facts"].(map[string]any)
		if failure.Code != "remote_source_unsupported" || failure.Details["reason"] != reason || failure.Details["effects"] != "none" || !strings.HasPrefix(failure.Message, test.message) || !reflect.DeepEqual(facts["remote_names"], paths) {
			t.Errorf("%s: %+v", reason, failure)
		}
	}
}
