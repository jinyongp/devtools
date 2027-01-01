//go:build !windows

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/execution"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/prompt"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/redact"
	"github.com/jinyongp/devtools/internal/remoterun"
)

func (a *App) remoteProject(ctx context.Context, request Request) (project.Context, *remoteFolder, *protocol.Error) {
	p, failure := a.resolveStoredProject(request.Options["dir"], "")
	if failure != nil {
		return p, nil, failure
	}
	if dockerMode() {
		return p, nil, unsupportedPlatform(execution.Command{Project: p, Invocation: request.Invocation}, "")
	}
	folder, failure := a.remoteFolder(ctx, p)
	return p, folder, failure
}

// checkRemote tells whether the hosts of a project can run commands.
func (a *App) checkRemote(ctx context.Context, streams IO, request Request) (any, *protocol.Error) {
	p, folder, failure := a.remoteProject(ctx, request)
	if failure != nil {
		return nil, failure
	}
	command := execution.Command{Project: p, Invocation: request.Invocation}
	hosts := map[string]project.RemoteHost{}
	if p.Remote != nil {
		hosts = p.Remote.Hosts
	}
	names := slices.Sorted(maps.Keys(hosts))
	if len(names) == 0 {
		return nil, remoteFailure(command, "", "remote_host_missing", "no_hosts", "This project has no [remote.hosts].",
			manual("Add [remote.hosts.NAME] with host_env = \"VARIABLE\" to devtools.toml, and set the variable to a host.", "config_write", nil))
	}
	if len(request.Args) > 0 {
		if names = request.Args; !slices.Contains(slices.Sorted(maps.Keys(hosts)), names[0]) {
			return nil, unknownPlace(names[0], hosts)
		}
	}
	items, failures := make([]map[string]any, len(names)), make([]*protocol.Error, len(names))
	wait := sync.WaitGroup{}
	for i, name := range names {
		variable := hosts[name].HostEnv
		items[i] = map[string]any{"name": name, "host_env": variable, "state": "not_set"}
		request := request
		request.Options = map[string]string{"on": name}
		places, failure := a.runPlaces(command, request)
		if failure != nil {
			if os.Getenv(variable) != "" || len(request.Args) > 0 {
				failures[i] = failure
			}
			continue
		}
		wait.Go(func() {
			r := a.remoteRun(streams, request, command, folder)
			r.label, r.place, r.client = "this command", places[0], folder.client(places[0])
			failures[i] = r.inspect(ctx, items[i])
		})
	}
	wait.Wait()
	for _, failure := range failures {
		if failure != nil {
			return nil, failure
		}
	}
	return map[string]any{"items": items}, nil
}

// inspect connects to a host and describes it.
func (r *remoteRun) inspect(ctx context.Context, item map[string]any) *protocol.Error {
	began := time.Now()
	session, err := r.client.Connect(ctx)
	answered(r.folder.data, r.place, !noAnswer(err))
	if err != nil {
		return r.failure(err, remoterun.Result{})
	}
	took := time.Since(began)
	seen, err := remoterun.Project{Folder: r.folder.folder, Host: r.place.name}.Inspect(ctx, session, os.Environ())
	if err != nil {
		return r.failure(err, remoterun.Result{})
	}
	slices.Sort(seen.Left)
	maps.Copy(item, map[string]any{
		"state": "ready", "os": session.Hello.OS, "arch": session.Hello.Arch, "connect_ms": took.Milliseconds(),
		"survives_disconnect": !seen.Ends, "omitted_variables": append([]string{}, seen.Left...),
	})
	if seen.MissingGit != "" {
		item["git_problem"] = seen.MissingGit
	} else {
		item["git"] = seen.Git
	}
	return nil
}

// attachRemote follows a command again.
func (a *App) attachRemote(ctx context.Context, streams IO, request Request) (any, *protocol.Error) {
	p, folder, failure := a.remoteProject(ctx, request)
	if failure != nil {
		return nil, failure
	}
	r, run, failure := a.chosenRun(ctx, streams, request, p, folder, false)
	if failure != nil {
		return nil, failure
	}
	note := remoteNote{}
	if err := json.Unmarshal(run.Note, &note); err != nil {
		note = remoteNote{Profile: p.Profile}
	}
	r.command.Output = note.Output
	connection, err := r.connect(ctx)
	answered(folder.data, r.place, !noAnswer(err))
	if err != nil {
		return nil, r.failure(err, remoterun.Result{})
	}
	result, failure := r.follow(ctx, nil, func(ctx context.Context, output *redact.Streams) (remoterun.Result, error) {
		command := r.following(note)
		command.Hide = func(secrets []string) error { return output.Add(secretPatterns(secrets)) }
		command.Started = func(remoterun.Exchanged) { r.notice(ctx, "Following %s on %s.", r.label, r.place.name) }
		return r.project.Attach(ctx, connection, run.Earlier, command, streams.In, output.Out, output.Err)
	}, connection)
	if failure != nil {
		return nil, failure
	}
	return result, nil
}

// stopRemote ends a command and forgets it.
func (a *App) stopRemote(ctx context.Context, streams IO, request Request) (any, *protocol.Error) {
	p, folder, failure := a.remoteProject(ctx, request)
	if failure != nil {
		return nil, failure
	}
	r, run, failure := a.chosenRun(ctx, streams, request, p, folder, true)
	if failure != nil {
		return nil, failure
	}
	connection, err := r.connect(ctx)
	answered(folder.data, r.place, !noAnswer(err))
	if err != nil {
		return nil, r.failure(err, remoterun.Result{})
	}
	running, err := r.project.Stop(ctx, connection, run.ID)
	if err != nil {
		return nil, r.failure(err, remoterun.Result{})
	}
	return map[string]any{"item": map[string]any{"id": run.ID, "command": r.label, "host": r.place.name}, "changed": running}, nil
}

// chosenRun finds the command that is meant. The user chooses one of several.
func (a *App) chosenRun(ctx context.Context, streams IO, request Request, p project.Context, folder *remoteFolder, attended bool) (*remoteRun, awaitedRun, *protocol.Error) {
	list := folder.awaited(ctx)
	command := execution.Command{Project: p, Invocation: request.Invocation}
	missing := func(reason, message string) *protocol.Error {
		return remoteFailure(command, "", "remote_run_not_found", reason, message)
	}
	if len(request.Args) > 0 {
		list = slices.DeleteFunc(list, func(run awaitedRun) bool { return run.ID != request.Args[0] })
		if len(list) == 0 {
			return nil, awaitedRun{}, missing("no_run", "No command with this ID waits for its result in this project.")
		}
	}
	if !attended {
		if free := slices.DeleteFunc(slices.Clone(list), func(run awaitedRun) bool { return run.attended }); len(free) > 0 || len(list) == 0 {
			list = free
		} else {
			run := list[0]
			return nil, run, missing("attended", fmt.Sprintf("Another devtools here already follows %s on %s.", run.label(), run.place.name))
		}
	}
	slices.SortStableFunc(list, func(x, y awaitedRun) int { return y.Started.Compare(x.Started) })
	index := 0
	switch {
	case len(list) == 0:
		return nil, awaitedRun{}, missing("no_run", "No command of this project waits for its result.")
	case len(list) > 1 && prompt.Allowed(questionConditions(streams, request)):
		question := prompt.Question{Label: "Command"}
		for _, run := range list {
			question.Choices = append(question.Choices, prompt.Choice{Label: run.described()})
		}
		var failure *protocol.Error
		if index, failure = askChoice(ctx, streams, question); failure != nil {
			return nil, awaitedRun{}, failure
		}
	case len(list) > 1:
		failure := argumentError("Several commands wait for their result. Choose one by its ID.", "id")
		runs := []map[string]any{}
		for _, run := range list {
			runs = append(runs, map[string]any{"id": run.ID, "command": run.label(), "host": run.place.name, "started_at": run.Started.UTC().Format(time.RFC3339)})
		}
		failure.Details["facts"] = map[string]any{"field": "id", "remote_runs": runs}
		failure.Details["remedies"] = []protocol.Remedy{}
		return nil, awaitedRun{}, failure
	}
	run := list[index]
	command.Name = run.Name
	if run.Name == "" {
		command.Exec = []string{run.Program}
	}
	r := a.remoteRun(streams, request, command, folder)
	if err := r.use(run.place); err != nil {
		return nil, run, remoteStorageError(err)
	}
	return r, run, nil
}

// remoteRunNames lists the commands to attach to or to stop.
func (a *App) remoteRunNames(query completionQuery, dir string) []string {
	p, failure := a.resolveStoredProject(dir, "")
	if failure != nil || p.Remote == nil {
		return nil
	}
	folder, failure := a.remoteFolder(query.Context, p)
	if failure != nil {
		return nil
	}
	names := []string{}
	for _, run := range folder.awaited(query.Context) {
		if run.attended && query.Command.Name == "remote attach" {
			continue
		}
		names = append(names, run.ID)
		if query.Descriptions != nil {
			query.Descriptions[run.ID] = run.described()
		}
	}
	return names
}

func (run awaitedRun) label() string { return commandLabel(run.Name, []string{run.Program}) }

// described tells commands apart in a list.
func (run awaitedRun) described() string {
	return fmt.Sprintf("%s on %s, started %s", run.label(), run.place.name, run.Started.Local().Format("Jan 2 15:04:05"))
}
