package remoterun

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/jinyongp/devtools/internal/paths"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/wire"
)

// runVariable tells a "dvt run" in a command on a host what it belongs to.
const runVariable = "DEVTOOLS_REMOTE_RUN"

type membership struct {
	// Token proves it to the process in Directory that holds the command.
	Token     string `json:"token"`
	Directory string `json:"directory"`
	// Root is the isolation root on the computer that started the command.
	Root string `json:"root,omitempty"`
}

// storage is what devtools uses on this host.
func (m membership) storage() paths.Directories {
	place, _ := paths.Isolated(home(filepath.Dir(filepath.Dir(m.Directory))).data())
	return place
}

// inside finds the command that this devtools belongs to.
func inside() (m membership, found bool) {
	text := os.Getenv(runVariable)
	return m, text != "" && json.Unmarshal([]byte(text), &m) == nil && filepath.IsAbs(m.Directory)
}

// Enter makes this devtools part of a command that runs here for another
// computer, if it is one.
func Enter() {
	if _, found := inside(); found {
		values.Elsewhere, protocol.GuidanceRoot = elsewhere, guidanceRoot
	}
}

// Inside reports whether the command that started this devtools runs here for
// another computer.
func Inside() bool {
	_, found := inside()
	return found
}

// guidanceRoot is for commands that the user types on the other computer.
func guidanceRoot(root string) string {
	if m, found := inside(); found && root == m.storage().IsolatedRoot {
		return m.Root
	}
	return root
}

// elsewhere gets the values from the computer that the command belongs to. A
// devtools with its own storage has its own values.
func elsewhere(ctx context.Context, root, profile, env string, inject bool, selection string) (snapshot *values.Snapshot, asked bool, failure *protocol.Error) {
	m, found := inside()
	if !found || root != m.storage().Data {
		return nil, false, nil
	}
	gone := protocol.NewError("remote_values_unavailable", "The command that this one belongs to ended, so its values are not available here.", 3, nil)
	connection, err := dial(m.Directory)
	if err != nil {
		return nil, true, gone
	}
	defer connection.Close()
	defer context.AfterFunc(ctx, func() { _ = connection.Close() })()
	s := wire.New(connection)
	var answer valuesAnswer
	err = writeOpening(connection, opening{Kind: valuesStream, Token: m.Token})
	if err == nil {
		err = s.Send(ValuesRequest{Profile: profile, Env: env, Selection: selection, Inject: inject})
	}
	if err == nil {
		err = s.Flush()
	}
	if err == nil {
		err = s.Receive(&answer)
	}
	switch {
	case ctx.Err() != nil:
		return nil, true, protocol.ContextError(ctx.Err())
	case err != nil || answer.Snapshot == nil && answer.Failure == nil:
		return nil, true, gone
	case answer.Failure != nil:
		return nil, true, answer.Failure.error()
	}
	snapshot, failure = answer.Snapshot.Snapshot()
	return snapshot, true, failure
}
