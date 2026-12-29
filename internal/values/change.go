package values

import (
	"context"
	"path/filepath"
	"time"

	"github.com/jinyongp/devtools/internal/maintenance"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/vault"
)

// Observation retains only metadata while the caller reads a file or stdin.
type Observation struct{ scope *valueScope }

func (s ModernStore) Observe(ctx context.Context, env string) (*Observation, *protocol.Error) {
	if !project.ValidProfile(s.Profile) {
		return nil, protocol.NewError("invalid_argument", "Invalid profile identifier.", 2, nil)
	}
	release, err := maintenance.AcquireShared(ctx, s.root())
	if err != nil {
		return nil, VaultError(ctx, err)
	}
	p, exists, err := s.readPublicHeld()
	release()
	if err != nil {
		return nil, VaultError(ctx, err)
	}
	scope := s.editScope(p, exists, time.Now())
	if _, ok := scope.environments[env]; env != "" && !ok {
		return nil, failure("env_not_found", "Create the selected env before using it.")
	}
	return &Observation{scope}, nil
}

// This admission lock is acquired without any disk gate. Old writers do
// not take it, so source and protection checks at commit are still required.
func (s ModernStore) lockWriter(ctx context.Context) (func(), *protocol.Error) {
	path := filepath.Join(s.root(), "vault", "writer-"+profilekey.Key(s.Profile)+".lock")
	release, e := maintenance.LockExclusive(ctx, path)
	if e != nil {
		return nil, VaultError(ctx, e)
	}
	return release, nil
}

func (m *valueScope) singleToken(c Change, inherit bool) string {
	if c.Action == "env.create" || c.Action == "env.remove" {
		return m.environment(c.Env)
	}
	return m.slot(c.Key, c.Env, inherit)
}

func (m *valueScope) sameSelection(latest *valueScope, c Change, input map[string]string) bool {
	if m.address != latest.address {
		return false
	}
	// A competing first publication can introduce other registrations. A
	// target already registered there is never treated as still absent.
	if !m.exists && latest.exists {
		if c.Action == "env.create" {
			_, present := latest.environments[c.Env]
			return !present
		}
		if c.Env != "" {
			return false
		}
		if input == nil {
			return (c.Action == "variable.set" || c.Action == "secret.set") && latest.values[c.Key].ID == ""
		}
		for k := range input {
			if latest.values[k].ID != "" {
				return false
			}
		}
		return true
	}
	if input == nil {
		return m.singleToken(c, false) == latest.singleToken(c, false)
	}
	for k := range input {
		if m.slot(k, c.Env, false) != latest.slot(k, c.Env, false) {
			return false
		}
	}
	return true
}

// Mutate accepts only replayable, already consumed input. Update remains a
// single execution of arbitrary callback code, including on contention.
func (s ModernStore) Mutate(ctx context.Context, c Change, initial *Observation) (_ ChangeResult, condition *protocol.Error) {
	defer func() { s.recoverChange(condition, c) }()
	var result ChangeResult
	if c.Revision != "" || c.IfMatch != "" || c.RequestID != "" || c.Bundle != nil || c.Generate != nil || c.Action == "secret.generate" || c.CreateOnly {
		return result, protocol.NewError("invalid_argument", "Use Apply for a managed change.", 2, nil)
	}
	var input map[string]string
	var e *protocol.Error
	if c.Action == "import" {
		if c.Import == nil || c.Import.Preview || c.Import.Bundle != "" || !c.Import.LayerOnly {
			return result, protocol.NewError("invalid_argument", "Use a layer import.", 2, nil)
		}
		input, e = ParseDotenv(c.Import.Content)
		if e != nil {
			return result, e
		}
	}
	if initial == nil {
		env := c.Env
		if c.Action == "env.create" || c.Action == "env.remove" {
			env = ""
		}
		initial, e = s.Observe(ctx, env)
		if e != nil {
			return result, e
		}
	}
	if initial.scope == nil || !project.ValidProfile(s.Profile) {
		return result, protocol.NewError("invalid_argument", "Use a valid profile observation.", 2, nil)
	}
	release, e := s.lockWriter(ctx)
	if e != nil {
		return result, e
	}
	defer release()
	check := func(p *vault.Profile, exists bool) bool {
		return initial.scope.sameSelection(s.editScope(p, exists, time.Now()), c, input)
	}
	for attempt := 0; ; attempt++ {
		retry := false
		_, e = s.updateOnce(ctx, func(editor *Editor) (bool, *protocol.Error) {
			var problem *protocol.Error
			if input != nil {
				result.Items, result.Changed, problem = editor.Import(input, c.Import.Variables, c.Env, c.Import.Overwrite)
			} else {
				result, problem = mutateChange(editor, c, nil)
			}
			return result.Changed, problem
		}, check, &retry)
		if !retry || attempt >= 2 {
			return result, e
		}
		s.beforeCommit = nil
	}
}
