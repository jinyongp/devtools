package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/jinyongp/devtools/internal/doctor"
	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/redact"
	"github.com/jinyongp/devtools/internal/services"
	"github.com/jinyongp/devtools/internal/tasks"
	"github.com/jinyongp/devtools/internal/values"
)

func (a *App) runCommand(ctx context.Context, streams IO, request Request) (_ any, failure *protocol.Error) {
	var command execution.Command
	on, placed := request.Options["on"]
	if len(request.Args) == 1 && dockerMode() && (!placed || on == project.Local) {
		return a.dockerRun(ctx, streams, request)
	}
	if len(request.Args) == 1 {
		p, err := a.resolveStoredProject(".", "")
		if err != nil {
			return nil, err
		}
		if profile := request.Options["profile"]; profile != "" {
			p.Profile = profile
		}
		var envOverride *string
		if env, explicit := request.Options["env"]; explicit {
			envOverride = &env
		}
		if err := execution.DockerModeError(p, request.Args, "", "system_write", dockerArgv([]string{"run"}, request)); err != nil {
			if len(request.Child) > 0 {
				err.Message += " Docker mode does not take arguments after the name; put them in the command's exec."
			}
			return nil, err
		}
		command, err = execution.ResolveConfigured(p, request.Args[0], envOverride, request.Child)
		if err != nil {
			return nil, err
		}
	} else {
		if len(request.Child) == 0 {
			return nil, argumentError("Supply a configured command name or an executable after --.", "command")
		}
		p, err := a.resolveStoredProject(".", request.Options["profile"])
		if err == nil && placed && request.Options["profile"] != "" {
			// The profile alone does not need the file that has the hosts.
			profile := p.Profile
			p, err = a.resolveStoredProject(".", "")
			p.Profile = profile
		}
		if err != nil {
			return nil, err
		}
		command, err = execution.ResolveDirect(p, request.Child, ".", request.Options["env"])
		if err != nil {
			return nil, err
		}
	}
	if selection, explicit := request.Options["bundle"]; explicit {
		command.Selection = selection
		command.BundleOverride = &selection
	}
	command.Invocation = request.Invocation
	if mode := request.Options["output"]; mode != "" {
		command.Output.Mode = redact.Mode(mode)
	}
	if mode := request.Options["stdout"]; mode != "" {
		command.Output.Stdout = redact.Mode(mode)
	}
	if mode := request.Options["stderr"]; mode != "" {
		command.Output.Stderr = redact.Mode(mode)
	}
	mode, modeErr := preparationMode(request.Options)
	if modeErr != nil {
		return nil, modeErr
	}
	if command.Name == "" && mode == network.PrepareOn {
		return nil, argumentError("--proxy requires a configured command with declared serve routes.", "proxy")
	}
	replace := request.Options["replace"] == "true"
	if replace && (len(command.Serve) == 0 || process.HasRunner(ctx)) {
		return nil, argumentError("--replace requires a configured, Devtools-controlled command with declared services.", "replace")
	}
	if result, err, handled := a.runElsewhere(ctx, streams, request, command, command.Name != "" && mode != network.PrepareOff); handled {
		if err != nil {
			return nil, err
		}
		return result, nil
	}
	if result, err, handled := forwardForegroundService(ctx, streams, command); handled {
		return result, err
	}
	var store services.Store
	var replacement *services.ForegroundReplacement
	prepareCtx := ctx
	if replace {
		var cancel context.CancelFunc
		prepareCtx, cancel = context.WithTimeout(ctx, execution.DefaultPreparationTimeout)
		defer cancel()
		var err *protocol.Error
		store, err = a.serviceStore()
		if err != nil {
			return nil, err
		}
		replacement, err = store.ObserveForegroundReplacement(prepareCtx, command)
		if err != nil {
			return nil, err
		}
	}
	needed := false
	if command.Name != "" {
		var e *protocol.Error
		needed, e = a.needsProxyPreparation(command.Project, []string{command.Name}, mode)
		if e != nil {
			return nil, e
		}
	}
	if needed {
		foreground := &foregroundNetworkRun{command: command, confirmHostsRecovery: a.hostsRecoveryConfirmation(streams, request, fmt.Sprintf(" and start %q", command.Name))}
		defer func() {
			if foreground.changed {
				if replace {
					protocol.WithOutcomes(failure, "partial", map[string]any{"name": "Network preparation", "state": "changed"})
				} else {
					protocol.WithEffects(failure, "partial")
				}
			}
		}()
		snapshots, e := a.prepareNetworkForExecution(prepareCtx, command.Project, []string{command.Name}, nil, map[string]*string{command.Name: command.EnvOverride}, streams, tasks.ID(), mode, false, foreground, map[string]string{command.Name: command.Selection})
		if e != nil {
			return nil, e
		}
		command.Network = snapshots[command.Name]
	}
	serving := ports.ClaimServing
	if command.Name != "" && !process.HasRunner(ctx) {
		command.ExecutionID = tasks.ID()
		if len(command.Serve) != 0 {
			serving = ports.CheckServing
			if replace {
				serving = ports.DeferServing
			}
		}
	}
	prepared, err := a.prepareExecution(prepareCtx, command, serving, streams)
	if err != nil && command.NeedsValues() && a.upgradedForExecution(prepareCtx, command.Project.Profile, err) {
		prepared, err = a.prepareExecution(prepareCtx, command, serving, streams)
	}
	if err != nil {
		return nil, err
	}
	prepared.Release = sync.OnceFunc(prepared.Release)
	var leaveForegroundOwner func()
	defer func() {
		prepared.Release()
		if leaveForegroundOwner != nil {
			leaveForegroundOwner()
		}
	}()
	checks := prepared.Checks(prepareCtx, os.Environ(), false)
	if !execution.ChecksPassed(checks) {
		return nil, doctor.FailureFor(checks, command.Diagnostic("foreground"))
	}
	if command.Name != "" && mode != network.PrepareOff {
		a.scheduleInstallation(ctx)
	}
	exit := 0
	if command.ExecutionID != "" {
		if !replace {
			store, err = a.serviceStore()
			if err != nil {
				return nil, err
			}
		}
		enter := func(ctx context.Context) (context.Context, *protocol.Error) {
			owned, leave, e := enterForegroundOwner(ctx, streams.In)
			if e == nil {
				leaveForegroundOwner = leave
			}
			return owned, e
		}
		exit, err = store.RunForeground(ctx, prepared, replacement, os.Environ(), streams.In, streams.Out, streams.Err, enter)
		if err != nil && len(command.Serve) == 0 && prepared.Command.ExecutionID != "" && foregroundTrackingDenied(err) {
			// A one-off command must retain its existing read-only execution
			// contract. Service ownership, in contrast, requires registration.
			exit, err = prepared.Execute(ctx, os.Environ(), nil, streams.In, streams.Out, streams.Err)
		}
	} else {
		exit, err = prepared.Execute(ctx, os.Environ(), nil, streams.In, streams.Out, streams.Err)
	}
	if err != nil {
		return nil, err
	}
	return processResult{ExitCode: exit}, nil
}

// upgradedForExecution brings values of an older version up to date after they
// were the reason for a failure. It reports true when another try makes sense.
func (a *App) upgradedForExecution(ctx context.Context, profile string, failure *protocol.Error) bool {
	if failure.Code != "migration_required" || failure.Details["domain"] != "values" {
		return false
	}
	data, condition := a.dataDirectory()
	return condition == nil && values.UpgradeProfileForExecution(ctx, filepath.Dir(data), profile) == nil
}

func foregroundTrackingDenied(condition *protocol.Error) bool {
	if condition == nil || condition.Code != "io_error" {
		return false
	}
	return condition.Details["phase"] == "register_execution" && (condition.Details["reason"] == "access_denied" || condition.Details["reason"] == "read_only")
}
