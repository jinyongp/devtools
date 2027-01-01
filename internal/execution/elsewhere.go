package execution

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jinyongp/devtools/internal/configcontract"
	"github.com/jinyongp/devtools/internal/doctor"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/vault"
)

// Elsewhere has the values for a command that runs on another computer. The
// tools that the command needs are checked there.
type Elsewhere struct {
	// Values are what the command gets, sorted by name.
	Values  []Delivered
	command Command
	// snapshot is nil for a command without values.
	snapshot  *values.Snapshot
	directory string
}

// Delivered is one value on its way to a command.
type Delivered struct {
	Name, Value string
	// Secret values must not be in the output.
	Secret bool
}

// ReadElsewhere reads the values of a command and checks what it requires of
// them. The caller must call Destroy.
func ReadElsewhere(ctx context.Context, command Command, dependencies Dependencies) (*Elsewhere, *protocol.Error) {
	e := &Elsewhere{command: command, directory: dependencies.VaultDirectory}
	if !command.Output.Valid() {
		return nil, protocol.NewError("invalid_argument", "Invalid output policy.", 2, nil)
	}
	var failure *protocol.Error
	if e.snapshot, failure = loadSnapshot(ctx, command, dependencies, command.Inject); failure != nil {
		return nil, failure
	}
	state, failure := snapshotState(command, e.snapshot)
	if failure == nil {
		failure = e.read(ctx, state)
	}
	if failure != nil {
		if e.snapshot != nil && e.snapshot.Metadata().PreparationChanged {
			protocol.WithEffects(failure, "partial")
		}
		e.Destroy()
		return nil, failure
	}
	return e, nil
}

func (e *Elsewhere) read(ctx context.Context, state *values.State) *protocol.Error {
	c := e.command
	checks := doctor.CheckRequirements(ctx, doctor.Input{
		Command: c.Name, Args: c.Arguments(), Profile: c.Project.Profile, Env: c.Env, State: state, Inject: c.Inject, CheckInjection: true,
		Requirements: project.Requirements{Vars: c.Requirements.Vars, Secs: c.Requirements.Secs}, Source: CommandSource(c),
	})
	if failure := doctor.FailureFor(checks, c.Diagnostic("foreground")); failure != nil || !c.Inject || state == nil {
		return failure
	}
	injected, failure := state.Environment(c.Env)
	if failure != nil {
		return failure
	}
	if failure := validateInjectedKeyspace(c, injected); failure != nil {
		return failure
	}
	secrets, failure := secretValues(state, c.Env)
	if failure != nil {
		return failure
	}
	for name, value := range injected {
		_, secret := secrets[name]
		e.Values = append(e.Values, Delivered{Name: name, Value: value, Secret: secret})
	}
	slices.SortFunc(e.Values, func(a, b Delivered) int { return cmp.Compare(a.Name, b.Name) })
	return nil
}

// Patterns are the values that must not be in the output.
func (e *Elsewhere) Patterns() [][]byte {
	patterns := [][]byte{}
	for _, v := range e.Values {
		if v.Secret && v.Value != "" {
			patterns = append(patterns, []byte(v.Value))
		}
	}
	return patterns
}

// Admit reports an error when the values must not be used any more, as after
// the vault was locked. It is called right before they are sent.
func (e *Elsewhere) Admit(ctx context.Context) *protocol.Error {
	if e.snapshot == nil {
		return nil
	}
	metadata := e.snapshot.Metadata()
	if expiry := metadata.EarliestExpiry; expiry != nil && !time.Now().Before(*expiry) {
		return snapshotError("value_expired")
	}
	id, err := vault.NewID()
	if err != nil {
		return snapshotError("input_snapshot_unavailable")
	}
	limited, cancel := context.WithTimeout(ctx, DefaultPreparationTimeout)
	defer cancel()
	admission, err := e.admission(limited, id, metadata)
	if err != nil {
		return admissionFailure(ctx, limited.Err(), err)
	}
	if err := admission.Finish(context.WithoutCancel(ctx), "spawned"); err != nil {
		return values.VaultError(ctx, err)
	}
	return nil
}

// admission gives the values more time first. The login and the files before
// can take longer than a start on this computer may.
func (e *Elsewhere) admission(ctx context.Context, id string, metadata values.SnapshotMetadata) (*vault.LaunchAdmission, error) {
	if metadata.Launch != nil {
		client, err := vault.OpenSessionClient(e.directory)
		if err != nil {
			return nil, err
		}
		ticket, err := client.Renew(ctx, *metadata.Launch)
		if err != nil {
			return nil, err
		}
		metadata.Launch = &ticket
	}
	return beginLaunch(ctx, e.directory, id, metadata)
}

func (e *Elsewhere) Destroy() {
	if e != nil {
		e.snapshot.Destroy()
		e.Values = nil
	}
}

// beginLaunch asks the vault whether a command can start with a snapshot. The
// result is nil when nobody has to be asked.
func beginLaunch(ctx context.Context, directory, id string, metadata values.SnapshotMetadata) (*vault.LaunchAdmission, error) {
	if ticket := metadata.Public; ticket != nil {
		return vault.BeginPublicLaunch(ctx, directory, id, *ticket)
	}
	if ticket := metadata.Launch; ticket != nil {
		client, err := vault.OpenSessionClient(directory)
		if err != nil {
			return nil, err
		}
		return client.BeginLaunch(ctx, id, *ticket)
	}
	return nil, nil
}

// admissionFailure explains an error of beginLaunch, whose own context ended
// with limit.
func admissionFailure(ctx context.Context, limit, err error) *protocol.Error {
	if condition := protocol.ContextError(limit); condition != nil && (errors.Is(err, vault.ErrLockPending) || errors.Is(err, limit)) {
		condition.Details = map[string]any{"phase": "prepare", "facts": map[string]any{"resource": "execution input admission"}}
		return condition
	}
	return values.VaultError(ctx, err)
}

// secretValues returns the secrets among the values that a command gets.
func secretValues(state *values.State, env string) (map[string]string, *protocol.Error) {
	list, failure := state.List(values.Secret, env)
	if failure != nil {
		return nil, failure
	}
	all, failure := state.Environment(env)
	if failure != nil {
		return nil, failure
	}
	secrets := make(map[string]string, len(list))
	for _, item := range list {
		secrets[item.Key] = all[item.Key]
	}
	return secrets, nil
}

// CommandSource finds the settings of a command in devtools.toml. It is nil
// without that file.
func CommandSource(c Command) func([]string) configcontract.Source {
	if c.Project.Document == nil {
		return nil
	}
	return func(path []string) configcontract.Source { return c.Project.Document.CommandSource(c.Name, path) }
}
