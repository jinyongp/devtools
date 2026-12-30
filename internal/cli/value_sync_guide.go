package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/prompt"
	"github.com/jinyongp/devtools/internal/valuesync"
	"github.com/jinyongp/devtools/internal/valuetransfer"
)

const newProjectChoice = "Create a new project"

// Replaceable so that the questions can be tested without a pty.
var askSyncChoice, askSyncName = prompt.Select, prompt.Line

// syncGuide asks on the terminal for what a first transfer needs.
type syncGuide struct {
	valueSync
	streams IO
	creates bool // a new project may be created
}

// guide returns nil unless a person can answer.
func (v valueSync) guide(streams IO, creates bool) valuetransfer.Guide {
	if !prompt.Allowed(questionConditions(streams, v.request)) {
		return nil
	}
	return syncGuide{valueSync: v, streams: streams, creates: creates}
}

func (g syncGuide) SignIn(ctx context.Context, host string, failure *valuesync.Failure) error {
	defer progress.Suspend(ctx)()
	state := g.provider.Title() + " is not signed in."
	if failure.Reason == valuesync.SessionExpired {
		state = "The " + g.provider.Title() + " sign-in has expired."
	}
	fmt.Fprintf(g.streams.Err, "%s Starting %s.\n", state, strings.Join(failure.Fix, " "))
	err := g.provider.Login(ctx, host, g.streams.In, g.streams.Err)
	fmt.Fprintln(g.streams.Err)
	return err
}

func (g syncGuide) Choose(ctx context.Context, host string, projects []valuesync.Project, place valuetransfer.Place) (project valuesync.Project, env string, err error) {
	where := g.request.Options["env"]
	if where == "" {
		where = "common"
	}
	defer fmt.Fprintln(g.streams.Err)
	notice := fmt.Sprintf("Link %s (%s) to %s project.\n", g.store.Profile, where, article(g.provider.Title()))
	created := false
	if place.Project == "" {
		choices := projectChoices(projects)
		if g.creates {
			choices = append(choices, prompt.Choice{Label: newProjectChoice, Pinned: true})
		}
		if len(choices) == 0 {
			return project, "", &valuetransfer.LinkError{Reason: valuetransfer.NoProjects}
		}
		index, err := g.ask(ctx, prompt.Question{Notice: notice, Label: "Project", Choices: choices}, "No project was selected. Nothing was changed.")
		if err != nil {
			return project, "", err
		}
		if created, notice = index == len(projects), ""; created {
			if project, err = g.create(ctx, host); err != nil {
				return project, "", err
			}
		} else {
			project = projects[index]
		}
	} else {
		project = projects[0]
	}
	// Follow-up commands name the place that was chosen here.
	g.request.Options["remote-project"] = project.Slug
	if env = place.Env; env != "" {
		return project, env, nil
	}
	if len(project.Envs) == 0 {
		return project, "", &valuetransfer.LinkError{Reason: valuetransfer.LinkMissing, Choices: []valuesync.Project{project}, Missing: []string{"env"}}
	}
	choices := []prompt.Choice{}
	for _, name := range project.Envs {
		choices = append(choices, prompt.Choice{Label: name})
	}
	canceled := "No environment was selected. Nothing was changed."
	if created {
		canceled = "No environment was selected. The new project stays in " + g.provider.Title() + "."
	}
	index, err := g.ask(ctx, prompt.Question{Notice: notice, Label: "Environment", Choices: choices}, canceled)
	if err != nil {
		return project, "", err
	}
	g.request.Options["remote-env"] = project.Envs[index]
	return project, project.Envs[index], nil
}

// projectChoices adds the slug to a name that several projects have.
func projectChoices(projects []valuesync.Project) []prompt.Choice {
	count := map[string]int{}
	for _, project := range projects {
		count[project.Name]++
	}
	choices := []prompt.Choice{}
	for _, project := range projects {
		label := project.Name
		if count[label] > 1 {
			label += " (" + project.Slug + ")"
		}
		choices = append(choices, prompt.Choice{Label: label})
	}
	return choices
}

func (g syncGuide) ask(ctx context.Context, question prompt.Question, canceled string) (int, error) {
	index, err := askSyncChoice(ctx, prompt.Streams(g.streams), question)
	return index, g.answerError(err, canceled)
}

func (g syncGuide) answerError(err error, canceled string) error {
	if errors.Is(err, prompt.ErrCanceled) {
		failure := g.newFailure("canceled", "canceled", "after_input_change", canceled, map[string]any{})
		failure.ExitCode = 130
		return failure
	}
	if failure := questionError(err); failure != nil {
		return failure
	}
	return nil
}

func (g syncGuide) create(ctx context.Context, host string) (valuesync.Project, error) {
	name, err := askSyncName(ctx, prompt.Streams(g.streams), fmt.Sprintf("New project name [%s]: ", g.store.Profile))
	if err = g.answerError(err, "No project was created. Nothing was changed."); err != nil {
		return valuesync.Project{}, err
	}
	if name = strings.TrimSpace(name); name == "" {
		name = g.store.Profile
	}
	done := progress.Begin(ctx, "Creating "+name+" in "+g.provider.Title())
	project, err := g.provider.CreateProject(ctx, host, name)
	done()
	var refused *valuesync.Failure
	if errors.As(err, &refused) && refused.Reason == valuesync.NotCreated {
		return project, g.newFailure("provider_not_linked", refused.Reason, "after_dependency_change", g.provider.Title()+" did not create the project.", map[string]any{},
			manual("Create it with this command to see why, then run this command again.", "system_write", g.provider.NewProject(name)))
	}
	return project, err
}
