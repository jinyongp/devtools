package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/valuetransfer"
)

const vaultStillWorks = " Nothing was changed, and commands keep using the vault values."

// failure turns a stopped transfer into a public error. Store and vault errors
// already explain themselves.
func (v valueSync) failure(err error) *protocol.Error {
	var stopped *valuetransfer.PushError
	if errors.As(err, &stopped) {
		return v.stoppedFailure(stopped)
	}
	var unrecorded *valuetransfer.UnrecordedError
	if errors.As(err, &unrecorded) {
		return v.unrecordedFailure(unrecorded)
	}
	var public *protocol.Error
	if errors.As(err, &public) {
		return public
	}
	if canceled := protocol.ContextError(err); canceled != nil {
		return canceled
	}
	var located *valuetransfer.RemoteError
	errors.As(err, &located)
	var link *valuetransfer.LinkError
	var blocked *valuetransfer.BlockedError
	var unsupported *valuetransfer.UnsupportedError
	var provider *valuesync.Failure
	switch {
	case errors.As(err, &link):
		return v.linkFailure(link)
	case errors.As(err, &blocked):
		return v.blockedFailure(blocked)
	case errors.As(err, &unsupported):
		return v.unsupportedFailure(unsupported)
	case errors.As(err, &provider):
		return v.providerFailure(provider, located)
	}
	return protocol.NewError("internal_error", "Values could not be transferred.", 1, nil)
}

func (v valueSync) newFailure(code, reason, retry, message string, facts map[string]any, remedies ...protocol.Remedy) *protocol.Error {
	facts["provider"] = v.provider.Name()
	if remedies == nil {
		remedies = []protocol.Remedy{}
	}
	return protocol.NewError(code, message, 3, map[string]any{
		"reason": reason, "retry": retry, "effects": "none", "facts": facts, "remedies": remedies,
		"target": map[string]any{"kind": "values", "name": "values " + v.command, "profile": v.store.Profile, "env": v.request.Options["env"]},
	})
}

func (v valueSync) local(message, effect string, argv []string) protocol.Remedy {
	return protocol.LocalAction(argv, nil, message, effect).Remedy(v.store.Invocation)
}

// again repeats this invocation once something outside devtools has changed.
func (v valueSync) again(message string) protocol.Remedy {
	effect, selection := "value_write", v.selection()
	if v.request.Options["dry-run"] == "true" {
		effect, selection = "read", append(selection, "--dry-run")
	}
	return v.local(message, effect, v.argv(v.command, true, selection...))
}

func manual(message, effect string, argv []string) protocol.Remedy {
	return protocol.Action{Argv: argv, Message: message, Effect: effect, Relation: protocol.ManualAction}.Remedy(protocol.InvocationContext{})
}

func (v valueSync) providerFailure(f *valuesync.Failure, located *valuetransfer.RemoteError) *protocol.Error {
	title, facts := v.provider.Title(), map[string]any{}
	if located != nil {
		facts["remote"] = located.Remote
	}
	install := func(verb string) protocol.Remedy {
		if len(f.Fix) == 0 {
			return manual(verb+" it as described at "+f.Help+", then run this command again.", "system_write", nil)
		}
		return manual(verb+" it, then run this command again.", "system_write", f.Fix)
	}
	const dependency = "after_dependency_change"
	switch f.Code {
	case valuesync.CLIMissing:
		facts["expected_version"] = ">=" + f.Required
		return v.newFailure(f.Code, f.Reason, dependency, "The "+f.Program+" command is not installed.", facts, install("Install"))
	case valuesync.CLIOutdated:
		facts["expected_version"] = ">=" + f.Required
		message := "The version of the installed " + f.Program + " command is unknown."
		if f.Observed != "" {
			facts["observed_version"] = f.Observed
			message = f.Program + " " + f.Observed + " is too old."
		}
		return v.newFailure(f.Code, f.Reason, dependency, message+" Version "+f.Required+" or later is required.", facts, install("Update"))
	case valuesync.LoginRequired:
		message := title + " is not signed in."
		if f.Reason == valuesync.SessionExpired {
			message = "The " + title + " sign-in has expired."
		} else if f.Reason == valuesync.LoginNotCompleted {
			message = "The " + title + " sign-in was not completed."
		}
		return v.newFailure(f.Code, f.Reason, dependency, message, facts, manual("Sign in with the browser, then run this command again.", "system_write", f.Fix))
	case valuesync.AccessDenied:
		message := "The signed-in " + title + " account cannot read this location, or it no longer exists."
		if f.Reason == valuesync.WriteDenied {
			message = "The signed-in " + title + " account cannot change values in this location. Nothing was changed."
		}
		remedies := []protocol.Remedy{manual("Check which account is signed in.", "read", f.Fix)}
		if located != nil && located.Linked {
			remedies = append(remedies, v.local("Unlink it to choose another location.", "value_write", v.argv("unlink", false)))
		}
		return v.newFailure(f.Code, f.Reason, dependency, message, facts, remedies...)
	}
	message, next := title+" could not be reached.", "Run it again when the connection is back."
	switch f.Reason {
	case valuesync.Timeout:
		message, next = title+" did not answer in time.", "Run it again later."
	case valuesync.RateLimited:
		message, next = title+" limited the number of requests.", "Run it again in a minute."
	case valuesync.ServerError:
		message, next = title+" reported a server error.", "Run it again later."
	case valuesync.InvalidResponse:
		message, next = "The answer from the "+f.Program+" command could not be read.", "Run it again. If this repeats, check that the "+f.Program+" command works on its own."
	}
	return v.newFailure(valuesync.Unavailable, f.Reason, dependency, message+vaultStillWorks, facts, v.again(next))
}

func (v valueSync) linkFailure(e *valuetransfer.LinkError) *protocol.Error {
	title, facts := v.provider.Title(), map[string]any{}
	if e.Choices != nil {
		choices := []map[string]any{}
		for _, project := range e.Choices {
			choices = append(choices, map[string]any{"project": project.Slug, "name": project.Name, "envs": project.Envs})
		}
		facts["remote_choices"] = choices
	}
	switch e.Reason {
	case valuetransfer.LinkConflict:
		facts["remote"] = *e.Remote
		return v.newFailure("provider_link_conflict", e.Reason, "after_input_change", "This environment is already linked to another "+title+" location.", facts,
			v.local("Unlink it before choosing another location.", "value_write", v.argv("unlink", false)))
	case valuetransfer.NoProjects:
		if v.command == "push" {
			return v.newFailure("provider_not_linked", e.Reason, "after_dependency_change", "This "+title+" account has no projects.", facts,
				manual("Create a project, then run this command again.", "system_write", v.provider.NewProject(v.store.Profile)))
		}
		return v.newFailure("provider_not_linked", e.Reason, "after_dependency_change", "This "+title+" account has no projects, so there is nothing to pull.", facts)
	case valuesync.NotFoundOrDenied:
		return v.newFailure(valuesync.AccessDenied, e.Reason, "after_input_change", "The signed-in "+title+" account has no such project or environment.", facts,
			v.choose("Choose a listed project and environment, then run this command again.", "project", "env"))
	}
	message := "Choose the project and environment to link, then run this command again."
	if len(e.Missing) == 1 {
		message = map[string]string{"project": "Choose the project to link, then run this command again.", "env": "Choose the environment to link, then run this command again."}[e.Missing[0]]
	}
	return v.newFailure("provider_not_linked", valuetransfer.LinkMissing, "after_input_change", "This environment is not linked to "+article(title)+" project.", facts, v.choose(message, e.Missing...))
}

// choose asks for the missing options and repeats the ones already given.
func (v valueSync) choose(message string, missing ...string) protocol.Remedy {
	kept := v
	kept.request.Options = map[string]string{}
	for name, value := range v.request.Options {
		kept.request.Options[name] = value
	}
	descriptions := map[string]string{"project": "Project from remote_choices.", "env": "Environment of the selected project."}
	inputs, details := []string{}, []protocol.ActionInput{}
	for _, name := range missing {
		delete(kept.request.Options, "remote-"+name)
		inputs = append(inputs, "remote-"+name)
		details = append(details, protocol.ActionInput{Name: "remote-" + name, Source: "selection", Methods: []string{"explicit_option"}, Description: descriptions[name]})
	}
	remedy := protocol.LocalAction(kept.argv(v.command, true, v.selection()...), inputs, message, "value_write").Remedy(v.store.Invocation)
	remedy.Inputs = details
	return remedy
}

func article(title string) string {
	if strings.ContainsAny(title[:1], "AEIOU") {
		return "an " + title
	}
	return "a " + title
}

func syncItems(items []valuetransfer.Item) []map[string]any {
	facts := []map[string]any{}
	for _, item := range items {
		fact := map[string]any{"key": item.Key, "state": item.State}
		if item.Reason != "" {
			fact["reason"] = item.Reason
		}
		facts = append(facts, fact)
	}
	return facts
}

func (v valueSync) blockedFailure(e *valuetransfer.BlockedError) *protocol.Error {
	title, facts := v.provider.Title(), map[string]any{}
	if e.Remote != (valuesync.Remote{}) {
		facts["remote"] = e.Remote
	}
	// A key that cannot be used is a mistake in the command, so it comes first.
	var rejected []valuetransfer.Item
	for _, item := range e.Items {
		if item.Action == valuesync.Reject {
			rejected = append(rejected, item)
		}
	}
	if len(rejected) > 0 {
		return v.rejectedFailure(rejected, facts)
	}
	facts["sync_items"] = syncItems(e.Items)
	if len(v.request.ListOptions["delete"]) > 0 {
		var deletions, restored []string
		for _, item := range e.Items {
			deletions, restored = append(deletions, "--delete", item.Key), append(restored, "--key", item.Key)
		}
		changed, back := "Preview deleting the changed value.", "Bring the value back to the vault instead."
		message := "1 key changed in " + title + " after it was deleted in the vault."
		if len(e.Items) > 1 {
			changed, back = "Preview deleting the changed values.", "Bring the values back to the vault instead."
			message = fmt.Sprintf("%d keys changed in %s after they were deleted in the vault.", len(e.Items), title)
		}
		return v.newFailure("sync_conflict", "remote_changed_after_delete", "after_input_change", message+" Nothing was changed.", facts,
			v.local(changed, "read", v.argv("push", false, append(deletions, "--overwrite", "--dry-run")...)),
			v.local(back, "value_write", v.argv("pull", false, restored...)))
	}
	return v.newFailure("sync_conflict", "values_differ", "after_input_change", countKeys(len(e.Items), "has", "have")+" different values in the vault and "+title+". Nothing was changed.", facts, v.conflictActions(e.Items)...)
}

// rejectedFailure explains keys to which the command does not apply. One
// reason is reported at a time, so that its next step fits every listed key.
func (v valueSync) rejectedFailure(rejected []valuetransfer.Item, facts map[string]any) *protocol.Error {
	title, reason := v.provider.Title(), rejected[0].Reason
	rejected = slices.DeleteFunc(rejected, func(item valuetransfer.Item) bool { return item.Reason != reason })
	facts["sync_items"] = syncItems(rejected)
	code, problem := "key_not_found", ""
	next := v.local("Compare both sides again.", "read", v.argv("push", true, "--dry-run"))
	switch reason {
	case valuesync.NotInRemote:
		problem = " not in " + title
		if v.command == "pull" {
			next = v.local("List the keys that can be pulled.", "read", v.argv("pull", true, "--dry-run"))
		}
	case valuesync.NotInVault:
		problem = " not in the vault"
		next = v.local("List the keys in the vault.", "read", v.vaultArgv("values", "list"))
		if v.command == "unlink" {
			// Such a key was shared and then removed from the vault.
			deleted := []string{}
			for _, item := range rejected {
				deleted = append(deleted, "--delete", item.Key)
			}
			next = v.local("Preview deleting it from "+title+", or bring it back with values pull --key.", "read", v.argv("push", false, append(deleted, "--dry-run")...))
		}
	case valuesync.Inherited:
		common := v
		common.request.Options = map[string]string{"profile": v.request.Options["profile"]}
		selection := []string{}
		for _, item := range rejected {
			selection = append(selection, "--key", item.Key)
		}
		preview := "Preview pushing the common value instead."
		if len(rejected) > 1 {
			preview = "Preview pushing the common values instead."
		}
		return v.newFailure(code, string(reason), "after_input_change", countKeys(len(rejected), "comes", "come")+" from common, not from "+v.request.Options["env"]+". Nothing was changed.", facts,
			v.local(preview, "read", common.argv("push", false, append(selection, "--dry-run")...)))
	case valuesync.NotShared:
		problem = " not shared with " + title
		next = v.local("List the shared keys.", "read", v.argv("status", false))
	case valuesync.StillInVault:
		code, problem = string(reason), " still in the vault"
		remedies := []protocol.Remedy{}
		for _, item := range rejected {
			remedies = append(remedies, v.local("Remove "+item.Key+" from the vault first.", "value_write", v.vaultArgv(string(item.Kind), "unset", item.Key)))
		}
		return v.newFailure(code, string(reason), "after_input_change", countKeys(len(rejected), "is", "are")+problem+". Nothing was changed.", facts, remedies...)
	}
	return v.newFailure(code, string(reason), "after_input_change", countKeys(len(rejected), "is", "are")+problem+". Nothing was changed.", facts, next)
}

// vaultArgv builds a command about the same profile and environment that does
// not talk to the provider.
func (v valueSync) vaultArgv(words ...string) []string {
	argv := append([]string{"devtools"}, words...)
	for _, name := range []string{"profile", "env"} {
		if value := v.request.Options[name]; value != "" {
			argv = append(argv, "--"+name, value)
		}
	}
	return argv
}

func (v valueSync) unsupportedFailure(e *valuetransfer.UnsupportedError) *protocol.Error {
	facts := map[string]any{"remote": e.Remote, "sync_items": syncItems(e.Items)}
	advice := "Change the values, or leave these keys out."
	if slices.ContainsFunc(e.Items, func(item valuetransfer.Item) bool {
		return item.State != valuesync.VaultOnly && item.State != valuesync.SameName
	}) {
		advice = "Change the values, or keep the keys private with values unlink --key."
	}
	return v.newFailure("value_not_supported", "value_not_supported", "after_input_change", countKeys(len(e.Items), "cannot", "cannot")+" be pushed to "+v.provider.Title()+". Nothing was changed.", facts,
		manual(advice, "value_write", nil))
}

// stoppedFailure reports a push that ended while it was changing the provider.
func (v valueSync) stoppedFailure(e *valuetransfer.PushError) *protocol.Error {
	title := v.provider.Title()
	done, pending, verb := "pushed", "not_pushed", "Pushed"
	if e.Deletes {
		done, pending, verb = "deleted", "not_deleted", "Deleted"
	}
	outcomes := []map[string]any{}
	add := func(state string, keys []string) {
		for _, key := range keys {
			outcomes = append(outcomes, map[string]any{"kind": "value", "name": key, "state": state})
		}
	}
	add(done, e.Done)
	add(pending, e.Pending)
	add("unknown", e.Unknown)
	facts := map[string]any{"remote": e.Remote, "outcomes": outcomes}
	compare := v.local("Compare both sides again.", "read", v.argv("push", true, "--dry-run"))
	if canceled := protocol.ContextError(e.Err); canceled != nil {
		result := v.newFailure(canceled.Code, canceled.Code, "inspect_first", canceled.Message, facts, compare)
		result.ExitCode = canceled.ExitCode
		result.Details["effects"] = pushEffects(e)
		return result
	}
	reason, ended, during := valuesync.InvalidResponse, "the request failed", title+" did not confirm every change"
	var failure *valuesync.Failure
	switch {
	case errors.Is(e.Err, valuesync.ErrMoved):
		reason, ended = "remote_changed", "another change was made in "+title
	case errors.As(e.Err, &failure):
		reason = failure.Reason
		switch {
		case failure.Code == valuesync.LoginRequired:
			ended = "the " + title + " sign-in ended"
		case failure.Code == valuesync.AccessDenied:
			ended = title + " refused the rest"
		case reason == valuesync.RateLimited:
			ended, during = title+" limited requests", title+" limited requests while keys were being "+done
		case reason == valuesync.Offline:
			ended, during = "the connection to "+title+" was lost", "The connection to "+title+" was lost while keys were being "+done
		case reason == valuesync.Timeout:
			ended, during = title+" stopped responding", title+" stopped responding while keys were being "+done
		case reason == valuesync.ServerError:
			ended, during = title+" reported a server error", title+" reported a server error while keys were being "+done
		}
	}
	if len(e.Unknown) > 0 {
		result := v.newFailure("push_outcome_unknown", reason, "inspect_first", during+".", facts, compare)
		result.Details["effects"] = pushEffects(e)
		return result
	}
	total := len(e.Done) + len(e.Pending)
	remedies := []protocol.Remedy{}
	when, rest := "", "push"
	if reason == valuesync.RateLimited {
		when = " in a minute"
	}
	if e.Deletes {
		rest = "delete"
	}
	next := "Run it again" + when + " to " + rest + " the remaining keys."
	if failure != nil && failure.Code == valuesync.LoginRequired {
		remedies = append(remedies, manual("Sign in with the browser.", "system_write", failure.Fix))
	} else if failure != nil && failure.Code == valuesync.AccessDenied {
		remedies = append(remedies, manual("Check which account is signed in.", "read", failure.Fix))
	}
	argv := v.argv("push", true, v.selection()...)
	if e.Deletes {
		// Deleted keys are gone, and naming one of them again would be an error.
		argv = v.argv("push", true)
		for _, key := range e.Pending {
			argv = append(argv, "--delete", key)
		}
		if v.request.Options["overwrite"] == "true" {
			argv = append(argv, "--overwrite")
		}
	}
	result := v.newFailure("push_incomplete", reason, "after_dependency_change", fmt.Sprintf("%s %d of %d keys before %s.", verb, len(e.Done), total, ended), facts, append(remedies, v.local(next, "value_write", argv))...)
	result.Details["effects"] = pushEffects(e)
	return result
}

func pushEffects(e *valuetransfer.PushError) string {
	switch {
	case len(e.Unknown) > 0:
		return "unknown"
	case len(e.Done) > 0:
		return "partial"
	}
	return "none"
}

// unrecordedFailure keeps the storage error, because that is what has to be
// solved, but says that the provider already changed.
func (v valueSync) unrecordedFailure(e *valuetransfer.UnrecordedError) *protocol.Error {
	cause := v.failure(e.Err)
	result := v.newFailure(cause.Code, "push_not_recorded", "after_dependency_change", "The values were pushed, but the vault could not record it: "+cause.Message, map[string]any{"remote": e.Remote}, v.again("Run it again to finish."))
	result.Details["effects"] = "partial"
	return result
}

func countKeys(count int, one, many string) string {
	if count == 1 {
		return "1 key " + one
	}
	return fmt.Sprintf("%d keys %s", count, many)
}

// conflictActions preview both ways out, because either replaces a value.
func (v valueSync) conflictActions(items []valuetransfer.Item) []protocol.Remedy {
	selection := []string{}
	if v.request.Options["all"] == "true" {
		selection = append(selection, "--all")
	} else {
		for _, item := range items {
			if item.Action == valuesync.Stop {
				selection = append(selection, "--key", item.Key)
			}
		}
	}
	selection = append(selection, "--overwrite", "--dry-run")
	return []protocol.Remedy{
		v.local("Preview taking the "+v.provider.Title()+" values.", "read", v.argv("pull", true, selection...)),
		v.local("Preview keeping the vault values.", "read", v.argv("push", true, selection...)),
	}
}
