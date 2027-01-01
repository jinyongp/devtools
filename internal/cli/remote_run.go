//go:build !windows

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/location"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/profilekey"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/redact"
	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/remoterun"
	"github.com/jinyongp/devtools/internal/values"
)

// patience is how long a lost connection is tried again when nobody sits at a
// terminal to stop it.
const patience = 2 * time.Minute

// remoteRun is one use of a command on another computer.
type remoteRun struct {
	app     *App
	streams IO
	command execution.Command
	label   string
	folder  *remoteFolder
	// notices is set when a person reads what happens.
	notices bool
	place   runPlace
	project remoterun.Project
	client  *remote.Client
	// moved is what the exchanges did.
	moved []remoterun.Exchanged
}

// remoteNote is what another process needs to follow a command.
type remoteNote struct {
	Profile string        `json:"profile"`
	Env     string        `json:"env"`
	Output  redact.Policy `json:"output"`
}

func (a *App) remoteRun(streams IO, request Request, command execution.Command, folder *remoteFolder) *remoteRun {
	return &remoteRun{
		app: a, streams: streams, command: command, label: commandLabel(command.Name, command.Exec), folder: folder,
		notices: request.OutputFormat == presentation.FormatText && !request.Agent,
	}
}

// notice tells a person what happens. The output belongs to the command.
func (r *remoteRun) notice(ctx context.Context, format string, arguments ...any) {
	if !r.notices {
		return
	}
	defer progress.Suspend(ctx)()
	fmt.Fprintf(r.streams.Err, format+"\n", arguments...)
}

// use selects a host.
func (r *remoteRun) use(place runPlace) error {
	project, err := r.folder.on(place)
	r.place, r.project, r.client = place, project, r.folder.client(place)
	r.project.Connect = r.connect
	if !r.notices || !process.OutputTTY(r.streams.Err) {
		r.project.Patience = patience
	}
	r.project.Notify = func(n remoterun.Notice) {
		if n == remoterun.ConnectionLost {
			r.notice(context.Background(), "Connection to %s was lost. %s is still running there. Reconnecting.", place.name, r.label)
		} else {
			r.notice(context.Background(), "Reconnected to %s.", place.name)
		}
	}
	return err
}

func (r *remoteRun) connect(ctx context.Context) (remoterun.Connection, error) {
	defer progress.Begin(ctx, "Connecting to "+r.place.name)()
	session, err := r.client.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return session, nil
}

// runElsewhere runs a command on another computer when the project or the user
// wants that. It reports false when the command has to run here. prepared tells
// that a command here would also finish an update.
func (a *App) runElsewhere(ctx context.Context, streams IO, request Request, command execution.Command, prepared bool) (processResult, *protocol.Error, bool) {
	places, failure := a.runPlaces(command, request)
	if failure != nil {
		return processResult{}, failure, true
	}
	if places[0].here() {
		return processResult{}, nil, false
	}
	folder, failure := a.remoteFolder(ctx, command.Project)
	if failure != nil {
		return processResult{}, failure, true
	}
	r := a.remoteRun(streams, request, command, folder)
	r.place = places[0]
	if err := folder.check(); err != nil {
		return processResult{}, r.failure(err, remoterun.Result{}), true
	}
	input, failure := a.readElsewhere(ctx, command)
	if failure != nil {
		return processResult{}, failure, true
	}
	defer input.Destroy()
	_, explicit := request.Options["on"]
	for i, place := range places {
		if place.here() {
			break
		}
		next := ""
		if !explicit && i+1 < len(places) {
			next = "Running " + r.label + " here."
			if !places[i+1].here() {
				next = "Trying " + places[i+1].name + "."
			}
		}
		if next != "" && folder.silent(place) {
			r.notice(ctx, "%s did not answer. %s", place.name, next)
			continue
		}
		if err := r.use(place); err != nil {
			return processResult{}, remoteStorageError(err), true
		}
		result, failure, unreachable := r.run(ctx, input, prepared)
		if unreachable == nil {
			answered(folder.data, place, true)
			folder.tidy(ctx)
			return result, failure, true
		}
		if next == "" {
			return processResult{}, r.failure(unreachable, remoterun.Result{}), true
		}
		answered(folder.data, place, !unreachable.Silent)
		if unreachable.Silent {
			r.notice(ctx, "%s did not answer. %s", place.name, next)
		} else {
			r.notice(ctx, "%s cannot be reached: %s. %s", place.name, unreachable.Reason, next)
		}
	}
	return processResult{}, nil, false
}

// readElsewhere reads the values for a command on another computer.
func (a *App) readElsewhere(ctx context.Context, command execution.Command) (*execution.Elsewhere, *protocol.Error) {
	dependencies, failure := a.executionDependencies(command)
	if failure != nil {
		return nil, failure
	}
	input, failure := execution.ReadElsewhere(ctx, command, dependencies)
	if failure != nil && a.upgradedForExecution(ctx, command.Project.Profile, failure) {
		input, failure = execution.ReadElsewhere(ctx, command, dependencies)
	}
	return input, failure
}

// run runs the command on the host. Without a connection, nothing happened and
// only the last result is set.
func (r *remoteRun) run(ctx context.Context, input *execution.Elsewhere, prepared bool) (processResult, *protocol.Error, *remote.UnreachableError) {
	fail := func(err error) (processResult, *protocol.Error, *remote.UnreachableError) {
		return processResult{}, r.failure(err, remoterun.Result{}), nil
	}
	left, _ := r.project.Earlier(ctx)
	for _, earlier := range left {
		connection, err := r.connect(ctx)
		if unreachable := unreachableError(err); unreachable != nil {
			return processResult{}, nil, unreachable
		}
		if err == nil {
			err = r.collect(ctx, connection, earlier)
		}
		if err != nil {
			return fail(err)
		}
	}
	var protected *redact.Streams
	command, err := r.described(ctx)
	if err != nil {
		return fail(err)
	}
	for _, value := range input.Values {
		command.Values = append(command.Values, remoterun.Value(value))
	}
	command.Hide = func(secrets []string) error { return protected.Add(secretPatterns(secrets)) }
	command.Started = func(sent remoterun.Exchanged) { r.started(ctx, sent) }
	// The folder is used until the command runs.
	reading, stop := context.WithCancel(ctx)
	defer stop()
	run, connection, err := r.begin(ctx, reading, stop, command)
	if unreachable := unreachableError(err); unreachable != nil {
		return processResult{}, nil, unreachable
	}
	if err != nil {
		return fail(err)
	}
	defer run.Close()
	if failure := input.Admit(ctx); failure != nil {
		connection.Close()
		return processResult{}, failure, nil
	}
	if prepared {
		r.app.scheduleInstallation(ctx)
	}
	result, failure := r.follow(ctx, input.Patterns(), func(ctx context.Context, streams *redact.Streams) (remoterun.Result, error) {
		protected = streams
		return run.Execute(ctx, connection, r.streams.In, streams.Out, streams.Err)
	}, connection)
	return result, failure, nil
}

// described tells how the command runs, without its values.
func (r *remoteRun) described(ctx context.Context) (remoterun.Command, error) {
	c := r.command
	command := r.following(remoteNote{Profile: c.Project.Profile, Env: c.Env, Output: c.Output})
	directory, err := location.Canonical(c.Directory)
	if err != nil {
		return command, err
	}
	command.Name, command.Arguments, command.Directory = c.Name, c.Arguments(), r.folder.inside(directory)
	command.Environment = os.Environ()
	command.Tools, command.Offset, command.Source = c.Requirements.Tools, c.Invocation.ExecutableOffset, execution.CommandSource(c)
	definition := c.Project.Commands[c.Name]
	command.Inputs, command.Outputs = r.folder.below(definition.Inputs), r.folder.below(definition.Outputs)
	for _, other := range c.Project.Commands {
		command.Declared = append(command.Declared, r.folder.below(other.Inputs)...)
	}
	slices.Sort(command.Declared)
	command.Declared = slices.Compact(command.Declared)
	return command, nil
}

// following is what a command needs from this process while it runs.
func (r *remoteRun) following(note remoteNote) remoterun.Command {
	root := filepath.Dir(r.folder.data)
	body, _ := json.Marshal(note)
	return remoterun.Command{
		Profile: note.Profile, Env: note.Env, Note: body, IsolatedRoot: r.folder.directories.IsolatedRoot,
		ProfileOf: func(name string) (string, *protocol.Error) {
			profile, failure := profilekey.ResolveName(root, name)
			return profile.Storage, failure
		},
		Answer: func(ctx context.Context, request remoterun.ValuesRequest) (*values.Snapshot, *protocol.Error) {
			read := func() (*values.Snapshot, *protocol.Error) {
				return values.CaptureCurrent(ctx, root, request.Profile, request.Env, request.Inject, time.Now(), request.Selection)
			}
			snapshot, failure := read()
			if failure != nil && r.app.upgradedForExecution(ctx, request.Profile, failure) {
				snapshot, failure = read()
			}
			return snapshot, failure
		},
	}
}

// begin reads the folder while the connection is made. What is wrong here comes
// before what is wrong there.
func (r *remoteRun) begin(ctx, reading context.Context, stop func(), command remoterun.Command) (*remoterun.Run, remoterun.Connection, error) {
	connecting, give := context.WithCancel(ctx)
	defer give()
	type answer struct {
		connection remoterun.Connection
		err        error
	}
	answers := make(chan answer, 1)
	go func() {
		connection, err := r.connect(connecting)
		if err != nil {
			stop()
		}
		answers <- answer{connection, err}
	}()
	run, err := r.project.Prepare(reading, command)
	stopped := reading.Err() != nil
	if err != nil {
		give()
	}
	connected := <-answers
	if err == nil && connected.err == nil {
		return run, connected.connection, nil
	}
	if err == nil {
		run.Close()
	}
	if connected.err == nil {
		connected.connection.Close()
	}
	if err == nil || stopped && connected.err != nil && ctx.Err() == nil {
		err = connected.err
	}
	return nil, nil, err
}

// follow shows the output of a command until it ends, and tells what came back.
func (r *remoteRun) follow(ctx context.Context, patterns [][]byte, start func(context.Context, *redact.Streams) (remoterun.Result, error), connection remoterun.Connection) (processResult, *protocol.Error) {
	diagnostic := r.command.Diagnostic("foreground")
	plan, err := redact.Resolve(r.command.Output, process.OutputTTY(r.streams.Out), process.OutputTTY(r.streams.Err), false)
	var protected *redact.Streams
	if err == nil {
		protected, err = redact.Protect(ctx, patterns, plan, r.streams.Out, r.streams.Err)
	}
	if err != nil {
		connection.Close()
		return processResult{}, execution.OutputProtectionFailure(err, diagnostic)
	}
	result, err := start(protected.Context, protected)
	var failure *protocol.Error
	if err != nil {
		failure = r.failure(err, result)
	} else if result.OutputFailure != nil && result.Code == 0 {
		failure = protocol.NewError("io_error", "Command stream handling failed.", 1, nil)
	}
	if protected.Close(ctx.Err() != nil || failure != nil) != nil {
		unsafe := protocol.NewError("output_protection_failed", "Protected output could not be delivered safely.", 1, nil)
		protocol.PreserveRecovery(unsafe, failure)
		failure = unsafe
	}
	if result.Lost > 0 {
		fmt.Fprintf(r.streams.Err, "%s of output from %s was dropped, because nobody was connected.\n", byteCount(result.Lost), r.place.name)
	}
	r.moved = append(r.moved, result.Sent, result.Received)
	r.received(ctx)
	if kept := r.kept(); len(kept) > 0 {
		failure = r.keptFailure(result, failure, kept)
	}
	return processResult{ExitCode: exitStatus(result.Code)}, failure
}

// exitStatus returns what this process can end with for an exit code of the
// host. Those of Windows have 32 bits, and only 8 of them get out of here.
func exitStatus(code int) int {
	const interrupted = 0xc000013a
	switch {
	case code == interrupted:
		// That is what Ctrl-C does there.
		return 130
	case code > 255 && code&0xff == 0:
		return 1
	}
	return code & 0xff
}

// collect gets the result of an earlier command, which the user did not wait
// for. One that still runs is left alone.
func (r *remoteRun) collect(ctx context.Context, connection remoterun.Connection, earlier remoterun.Earlier) error {
	c, err := r.project.Collect(ctx, connection, earlier)
	r.moved = append(r.moved, c.Received)
	if err != nil || !c.Exists || c.Running {
		return err
	}
	how := fmt.Sprintf("exit code %d", c.Code)
	if c.Unknown {
		how = "it is unknown how it ended"
	}
	changes := ""
	if list := changedItems(c.Received); len(list) > 0 {
		changes = ", " + joinWords(list)
	}
	r.notice(ctx, "Received the result of the earlier %s on %s: %s%s.", commandLabel(earlier.Name, []string{earlier.Program}), r.place.name, how, changes)
	// That was told now.
	r.moved[len(r.moved)-1] = onlyKept(c.Received)
	return nil
}

// started tells where the command runs.
func (r *remoteRun) started(ctx context.Context, sent remoterun.Exchanged) {
	text := fmt.Sprintf("Running %s on %s.", r.label, r.place.name)
	if n := sent.Files.Sent; n > 0 {
		text += fmt.Sprintf(" Sent %s.", counted(n, "file"))
	}
	r.notice(ctx, "%s", text)
	where, missing := r.place.name, sent.Git.MissingThere
	if sent.Git.MissingHere != "" {
		where, missing = "this computer", sent.Git.MissingHere
	}
	if missing != "" {
		r.notice(ctx, "%s on %s. Commits, tags and staged changes were not sent.", missing, where)
	}
	if left := sent.Git.LeftThere; len(left) > 0 {
		r.notice(ctx, "%s cannot hold the names of %s. They were not sent.", r.place.name, joinWords(referenceNames(left)))
	}
}

func secretPatterns(secrets []string) [][]byte {
	patterns := make([][]byte, 0, len(secrets))
	for _, secret := range secrets {
		if secret != "" {
			patterns = append(patterns, []byte(secret))
		}
	}
	return patterns
}

func unreachableError(err error) *remote.UnreachableError {
	var unreachable *remote.UnreachableError
	errors.As(err, &unreachable)
	return unreachable
}
