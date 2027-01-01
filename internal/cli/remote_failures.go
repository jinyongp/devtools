//go:build !windows

package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/doctor"
	"github.com/jinyongp/devtools/internal/foldersync"
	"github.com/jinyongp/devtools/internal/gitsync"
	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/remote"
	"github.com/jinyongp/devtools/internal/remoterun"
)

// failure explains an error of a remote run.
func (r *remoteRun) failure(err error, result remoterun.Result) *protocol.Error {
	host, label := r.place.name, r.label
	fail := func(code, reason, message string, remedies ...protocol.Remedy) *protocol.Error {
		return remoteFailure(r.command, host, code, reason, message, remedies...)
	}
	var public *protocol.Error
	var requirements *remoterun.RequirementsError
	var signal process.SignalError
	var lost *remoterun.LostError
	var unreachable *remote.UnreachableError
	var login *remote.LoginError
	var notReady *remote.NotReadyError
	var noRelease *remote.NoReleaseError
	var download *remote.DownloadError
	var input *foldersync.InputMissingError
	var names *foldersync.NamesError
	var links *foldersync.LinksError
	switch {
	case errors.As(err, &requirements):
		failure := doctor.FailureFor(requirements.Checks, r.command.Diagnostic("foreground"))
		if failure == nil {
			break
		}
		return onHost(failure, host)
	case errors.As(err, &public):
		return onHost(public, host)
	case errors.Is(err, remoterun.ErrDetached):
		return r.left(result)
	case errors.As(err, &lost):
		return r.unknown(result)
	case errors.Is(err, remoterun.ErrUnknown):
		failure := fail("remote_result_unknown", "host_forgot", fmt.Sprintf("%s does not know how %s ended, as after a restart. It was not run again. What it changed is here.", host, label))
		failure.Details["effects"], failure.Details["retry"] = "unknown", "inspect_first"
		return failure
	case errors.Is(err, remoterun.ErrNeverStarted):
		return fail("remote_unreachable", "connection_lost", fmt.Sprintf("Connection to %s was lost before %s started. It did not run.", host, label),
			manual("Run it again when the connection is back.", "system_write", nil))
	case errors.As(err, &signal), errors.Is(err, context.Canceled):
		return protocol.ContextError(context.Canceled)
	case errors.Is(err, remoterun.ErrAttended):
		return fail("remote_run_not_found", "attended", fmt.Sprintf("Another devtools here already waits for %s on %s.", label, host))
	case errors.Is(err, remoterun.ErrNoCommand):
		return fail("remote_run_not_found", "no_run", "No command waits for its result.")
	case errors.Is(err, remote.ErrNoSSH):
		return fail("remote_unreachable", "ssh_missing", "ssh is not installed on this computer.", manual("Install an OpenSSH client, then run this again.", "system_write", nil))
	case errors.As(err, &unreachable):
		message := host + " did not answer."
		if !unreachable.Silent {
			message = fmt.Sprintf("%s cannot be reached: %s.", host, strings.TrimRight(unreachable.Reason, "."))
		}
		return fail("remote_unreachable", "no_connection", message, manual("Check that this command works, then run it again.", "read", []string{"ssh", r.place.address, "true"}))
	case errors.As(err, &login):
		return fail("remote_login_failed", "login", fmt.Sprintf("The login to %s failed: %s.", host, strings.TrimRight(login.Reason, ".")),
			manual("devtools cannot answer questions of ssh. Make this command work without one, then run it again.", "system_write", []string{"ssh", r.place.address, "true"}))
	case errors.As(err, &notReady):
		return fail("remote_not_ready", "host", fmt.Sprintf("Commands cannot run on %s: %s.", host, strings.TrimRight(notReady.Reason, ".")))
	case errors.As(err, &noRelease):
		return fail("remote_not_ready", "no_release", fmt.Sprintf("Commands cannot run on %s: %s.", host, noRelease.Error()), manual("Use a released version of devtools.", "system_write", nil))
	case errors.As(err, &download):
		return fail("remote_download_failed", "download", fmt.Sprintf("devtools for %s could not be downloaded: %s.", host, sentence(download.Err)), manual("Run it again when GitHub can be reached.", "system_write", nil))
	case errors.Is(err, foldersync.ErrExcludeMissing):
		failure := fail("remote_exclude_missing", "no_repository", fmt.Sprintf("devtools does not know which files of this project not to send to %s. It is not a Git repository.", host),
			manual(`Name them in devtools.toml, as in exclude = ["node_modules/", ".env"] below [remote]. Use exclude = [] to send everything.`, "config_write", nil))
		failure.Details["retry"] = "after_input_change"
		return failure
	case errors.As(err, &input):
		return fail("remote_input_missing", "no_input", fmt.Sprintf("%s needs %s, which does not exist.", label, r.folder.shown(input.Path)))
	case errors.As(err, &names):
		failure := fail("remote_source_unsupported", "names", fmt.Sprintf("%s cannot hold all of these names: %s.", host, strings.Join(names.Paths, ", ")), manual("Rename them, or leave them out with exclude below [remote].", "config_write", nil))
		failure.Details["facts"].(map[string]any)["remote_names"] = names.Paths
		return failure
	case errors.As(err, &links):
		failure := fail("remote_source_unsupported", "links", fmt.Sprintf("You cannot create links on %s, such as %s.", host, links.Paths[0]),
			manual("Turn on Developer Mode in the Windows settings there, or leave the links out with exclude below [remote].", "system_write", nil))
		failure.Details["facts"].(map[string]any)["remote_names"] = links.Paths
		return failure
	}
	if result.Started {
		failure := fail("remote_transfer_failed", "receive", fmt.Sprintf("%s ended on %s with exit code %d, but what it changed did not arrive: %s.", label, host, result.Code, sentence(err)), r.attach(result.ID, "Get the rest."))
		failure.Details["effects"], failure.Details["retry"] = "partial", "after_dependency_change"
		return failure
	}
	return fail("remote_transfer_failed", "send", fmt.Sprintf("The files could not be sent to %s: %s. %s did not run.", host, sentence(err), label))
}

// onHost adds where something happened to an error that is the same here.
func onHost(failure *protocol.Error, host string) *protocol.Error {
	if failure.Details == nil {
		failure.Details = map[string]any{}
	}
	facts, _ := failure.Details["facts"].(map[string]any)
	facts = maps.Clone(facts)
	if facts == nil {
		facts = map[string]any{}
	}
	facts["remote_host"] = host
	failure.Details["facts"] = facts
	return failure
}

// attach is the command that follows a command again.
func (r *remoteRun) attach(id, message string) protocol.Remedy {
	argv := []string{"devtools", "remote", "attach"}
	if len(r.folder.awaited(context.Background())) > 1 {
		argv = append(argv, id)
	}
	return protocol.LocalAction(argv, nil, message, "system_write").Remedy(r.command.Invocation)
}

// left describes a command that the user stopped to wait for.
func (r *remoteRun) left(result remoterun.Result) *protocol.Error {
	message, next := fmt.Sprintf("Stopped waiting. %s is still running on %s.", r.label, r.place.name), "See the rest of its output and get its result."
	switch {
	case result.Ended:
		message, next = fmt.Sprintf("Stopped waiting. %s ended on %s with exit code %d.", r.label, r.place.name, result.Code), "Get what it changed."
	case !result.Started:
		message = fmt.Sprintf("Stopped waiting. %s can still be running on %s.", r.label, r.place.name)
	}
	failure := remoteFailure(r.command, r.place.name, "canceled", "detached", message, r.attach(result.ID, next))
	failure.ExitCode = 130
	failure.Details["effects"], failure.Details["retry"] = "unknown", "inspect_first"
	return failure
}

// unknown describes a command whose connection did not come back.
func (r *remoteRun) unknown(result remoterun.Result) *protocol.Error {
	message := fmt.Sprintf("Connection to %s was lost and the result of %s is unknown. It may still be running. It was not run again.", r.place.name, r.label)
	if result.Ended {
		message = fmt.Sprintf("Connection to %s was lost after %s ended with exit code %d. What it changed did not all arrive.", r.place.name, r.label, result.Code)
	}
	failure := remoteFailure(r.command, r.place.name, "remote_result_unknown", "connection_lost", message,
		r.attach(result.ID, "Get its output, exit code and files when "+r.place.name+" can be reached."))
	failure.Details["effects"], failure.Details["retry"] = "unknown", "inspect_first"
	return failure
}

// received tells what a command changed here.
func (r *remoteRun) received(ctx context.Context) {
	if list := changedItems(r.moved...); len(list) > 0 {
		r.notice(ctx, "Received %s from %s.", joinWords(list), r.place.name)
	}
	repositories := []string{}
	for _, moved := range r.moved {
		for _, root := range moved.Git.StayedThere {
			if !slices.Contains(repositories, root) {
				repositories = append(repositories, root)
			}
		}
	}
	if len(repositories) > 0 {
		r.notice(ctx, "The Git history of %s stayed on %s. Its files are here.", joinWords(repositories), r.place.name)
	}
}

// changedItems names what exchanges changed here.
func changedItems(moved ...remoterun.Exchanged) []string {
	files, references, outputs := 0, []gitsync.Reference{}, []string{}
	for _, m := range moved {
		files += m.Files.Received
		for _, reference := range m.Git.Updated {
			if !slices.Contains(references, reference) {
				references = append(references, reference)
			}
		}
		for _, output := range m.Files.Outputs {
			if !slices.Contains(outputs, output) {
				outputs = append(outputs, output)
			}
		}
	}
	list := []string{}
	if files > 0 {
		list = append(list, counted(files, "changed file"))
	}
	return append(append(list, referenceNames(references)...), some(outputs, "output")...)
}

// referenceNames tells which branches and tags are meant, or how many.
func referenceNames(list []gitsync.Reference) []string {
	names := map[string][]string{}
	for _, reference := range list {
		kind, name := "other reference", reference.Name
		for prefix, known := range map[string]string{"refs/heads/": "branch", "refs/tags/": "tag"} {
			if short, found := strings.CutPrefix(reference.Name, prefix); found {
				kind, name = known, short
			}
		}
		if reference.Name == "refs/stash" {
			kind, name = "stash", ""
		}
		if reference.Name == "HEAD" {
			continue
		}
		text := strings.TrimSpace(kind + " " + name)
		if reference.Root != "" {
			text += " in " + reference.Root
		}
		names[kind] = append(names[kind], text)
	}
	result := []string{}
	for _, kind := range []string{"branch", "tag", "stash", "other reference"} {
		if kind == "other reference" && len(names[kind]) > 0 {
			result = append(result, counted(len(names[kind]), kind))
			continue
		}
		result = append(result, some(names[kind], kind)...)
	}
	return result
}

// some names a few things and counts many.
func some(names []string, kind string) []string {
	if len(names) <= 3 {
		return names
	}
	return []string{counted(len(names), kind)}
}

func counted(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	if strings.HasSuffix(what, "ch") || strings.HasSuffix(what, "sh") {
		what += "e"
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func joinWords(list []string) string {
	if len(list) < 2 {
		return strings.Join(list, "")
	}
	return strings.Join(list[:len(list)-1], ", ") + " and " + list[len(list)-1]
}

func byteCount(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%d KiB", (n+1023)>>10)
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// onlyKept leaves out what was told already.
func onlyKept(moved remoterun.Exchanged) remoterun.Exchanged {
	moved.Files.Received, moved.Files.Outputs, moved.Git.Updated = 0, nil, nil
	return moved
}

// kept lists what did not come back as it is on the host. Nothing of it is lost.
func (r *remoteRun) kept() []map[string]any {
	list := []map[string]any{}
	add := func(kind, name, saved string) {
		item := map[string]any{"kind": kind, "name": name}
		if saved != "" {
			item["saved"] = saved
		}
		if !slices.ContainsFunc(list, func(other map[string]any) bool { return maps.Equal(other, item) }) {
			list = append(list, item)
		}
	}
	for _, m := range r.moved {
		for _, file := range m.Files.Kept {
			if file.Saved == "" {
				add("deleted_file", file.Path, "")
			} else {
				add("file", file.Path, file.Saved)
			}
		}
		for _, saved := range m.Git.Saved {
			add("reference", inRepository(saved.Root, saved.Name), saved.As)
		}
		for _, root := range m.Git.HeadKept {
			// A saved HEAD tells the same.
			if !slices.ContainsFunc(m.Git.Saved, func(s gitsync.Saved) bool { return s.Root == root }) {
				add("head", inRepository(root, "HEAD"), "")
			}
		}
		for _, root := range m.Git.IndexKept {
			add("index", inRepository(root, "staged changes"), "")
		}
		for _, file := range m.Files.Left {
			add("left_file", file, "")
		}
		for _, reference := range m.Git.LeftHere {
			add("left_reference", inRepository(reference.Root, reference.Name), "")
		}
	}
	return list
}

func inRepository(root, name string) string {
	if root == "" {
		return name
	}
	return name + " in " + path.Clean(root)
}

// keptFailure reports what stayed as it is here. Another failure keeps its own
// message.
func (r *remoteRun) keptFailure(result remoterun.Result, failure *protocol.Error, kept []map[string]any) *protocol.Error {
	if failure == nil {
		message := fmt.Sprintf("%s finished on %s with exit code %d, but not all that it changed could be applied here. What is here was kept.", r.label, r.place.name, result.Code)
		remedies := []protocol.Remedy{}
		for _, m := range r.moved {
			for _, saved := range m.Git.Saved {
				if branch, found := strings.CutPrefix(saved.Name, "refs/heads/"); found && saved.Root == "" && len(remedies) == 0 {
					remedies = append(remedies, manual("Compare the branch with yours.", "read", []string{"git", "log", branch + "..." + saved.As}))
				}
			}
		}
		failure = remoteFailure(r.command, r.place.name, "remote_changes_kept", "changed_on_both_sides", message, remedies...)
		failure.Details["effects"], failure.Details["retry"] = "partial", "inspect_first"
		if failure.ExitCode = exitStatus(result.Code); result.Code == 0 {
			failure.ExitCode = 3
		}
	}
	onHost(failure, r.place.name).Details["facts"].(map[string]any)["remote_kept"] = kept
	return failure
}
