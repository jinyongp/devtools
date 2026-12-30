package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/valuetransfer"
)

const vaultStillWorks = " Nothing was changed, and commands keep using the vault values."

// failure turns a stopped transfer into a public error. Store and vault errors
// already explain themselves.
func (v valueSync) failure(err error) *protocol.Error {
	var public *protocol.Error
	if errors.As(err, &public) {
		return public
	}
	if canceled := protocol.ContextError(err); canceled != nil {
		return canceled
	}
	var remote *valuesync.Remote
	var located *valuetransfer.RemoteError
	if errors.As(err, &located) {
		remote = &located.Remote
	}
	var link *valuetransfer.LinkError
	var blocked *valuetransfer.BlockedError
	var provider *valuesync.Failure
	switch {
	case errors.As(err, &link):
		return v.linkFailure(link)
	case errors.As(err, &blocked):
		return v.blockedFailure(blocked)
	case errors.As(err, &provider):
		return v.providerFailure(provider, remote)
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

func (v valueSync) providerFailure(f *valuesync.Failure, remote *valuesync.Remote) *protocol.Error {
	title, facts := v.provider.Title(), map[string]any{}
	if remote != nil {
		facts["remote"] = *remote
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
		}
		return v.newFailure(f.Code, f.Reason, dependency, message, facts, manual("Sign in with the browser, then run this command again.", "system_write", f.Fix))
	case valuesync.AccessDenied:
		return v.newFailure(f.Code, f.Reason, dependency, "The signed-in "+title+" account cannot read this location, or it no longer exists.", facts, manual("Check which account is signed in.", "read", f.Fix))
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
			v.local("Use the existing link by leaving out the remote options.", "value_write", v.argv(v.command, false, v.selection()...)))
	case valuetransfer.NoProjects:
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
	title, facts := v.provider.Title(), map[string]any{"remote": e.Remote}
	// A key that cannot be used is a mistake in the command, so it comes first.
	var rejected []valuetransfer.Item
	for _, item := range e.Items {
		if item.Action == valuesync.Reject {
			rejected = append(rejected, item)
		}
	}
	if len(rejected) > 0 {
		facts["sync_items"] = syncItems(rejected)
		return v.newFailure("key_not_found", string(rejected[0].Reason), "after_input_change", countKeys(len(rejected), "is", "are")+" not in "+title+". Nothing was changed.", facts,
			v.local("List the keys that can be pulled.", "read", v.argv("pull", true, "--dry-run")))
	}
	facts["sync_items"] = syncItems(e.Items)
	return v.newFailure("sync_conflict", "values_differ", "after_input_change", countKeys(len(e.Items), "has", "have")+" different values in the vault and "+title+". Nothing was changed.", facts, v.conflictActions(e.Items)...)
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
	}
}
