package cli

import (
	"bytes"
	"context"
	"io"
	"sync"

	"github.com/jinyongp/devtools/internal/cli/presentation"
	"github.com/jinyongp/devtools/internal/cliui"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/protocol"
)

type outputController struct {
	app             *App
	streams         IO
	environment     presentation.Environment
	decision        presentation.Decision
	operation       string
	invocation      protocol.InvocationContext
	requestID       string
	displayContext  presentation.DisplayContext
	handlerReturned bool
}

type responseContextKey struct{}

type responseContext struct {
	format    presentation.Format
	requestID string
	agent     bool
}

func (o *outputController) progressContext(ctx context.Context, mode OutputMode) (context.Context, func()) {
	response := responseContext{format: o.decision.Format, requestID: o.requestID, agent: len(o.environment.Signals) > 0}
	ctx = context.WithValue(ctx, responseContextKey{}, response)
	if o.streams.Err == nil || response.format != presentation.FormatText || response.agent || mode != OutputJSON && mode != OutputPassthrough {
		return ctx, func() {}
	}
	options := textOptions(o.environment, true)
	feedback := cliui.NewProgress(o.streams.Err, cliui.ProgressOptions{Animate: options.SGR, Color: options.Color, Width: options.Width})
	ctx = progress.WithObserver(ctx, feedback.Observe)
	finish := progress.Begin(ctx, "Running devtools "+o.operation)
	return ctx, func() {
		finish()
		feedback.Close()
	}
}

func (o *outputController) outputError(code, message string) *protocol.Error {
	effects, retry := "none", "after_dependency_change"
	if o.handlerReturned {
		effects, retry = "unknown", "inspect_first"
	}
	details := map[string]any{"phase": "render", "effects": effects, "retry": retry}
	if o.requestID != "" {
		details["request_id"] = o.requestID
	}
	return protocol.NewError(code, message, 1, details)
}

func (o *outputController) prepareError(e *protocol.Error) *protocol.Error {
	if e.Details == nil {
		e.Details = map[string]any{}
	}
	e = protocol.Public(e, o.operation)
	e.Details = protocol.BindGuidance(e.Details, o.invocation, o.app.ResolveAction).(map[string]any)
	return e
}

func (o *outputController) failure(e *protocol.Error) int {
	e = o.prepareError(e)
	var public bytes.Buffer
	if protocol.Failure(&public, e) != nil {
		e = o.prepareError(o.outputError("io_error", "Cannot write output."))
		public.Reset()
		if protocol.Failure(&public, e) != nil {
			return 1
		}
	}
	return o.publish(public.Bytes(), e.ExitCode, true)
}

func (o *outputController) success(data any) int {
	var public bytes.Buffer
	if protocol.Success(&public, protocol.BindGuidance(data, o.invocation, o.app.ResolveAction)) != nil {
		return o.failure(o.outputError("io_error", "Cannot write output."))
	}
	return o.publish(public.Bytes(), 0, false)
}

func (o *outputController) publish(public []byte, exit int, failure bool) int {
	data := public
	if o.decision.Format == presentation.FormatText {
		build, render := o.app.buildDocument, o.app.renderDocument
		if o.invocation.RootSource != "" {
			registry := sync.OnceValue(o.app.profileNamesForDisplay)
			o.displayContext.ProfileName = func(profile string) string { return registry().Resolve(profile).Name }
		}
		if build == nil {
			build = func(command string, public []byte) (cliui.Document, error) {
				return presentation.BuildWithContext(command, public, o.app.presentationInputs(command), o.displayContext)
			}
		}
		if render == nil {
			render = cliui.Render
		}
		document, err := build(o.operation, public)
		if err == nil {
			data, err = render(document, textOptions(o.environment, failure))
		}
		if err != nil {
			document, err = presentation.BuildGenericWithContext(o.operation, public, o.displayContext)
			if err == nil {
				data, err = render(document, textOptions(o.environment, failure))
			}
		}
		if err != nil {
			if !failure {
				// Do not recurse through a renderer that just failed twice.
				e := o.prepareError(o.outputError("internal_error", "Cannot render output."))
				var encoded bytes.Buffer
				if protocol.Failure(&encoded, e) != nil {
					return 1
				}
				public, exit, failure = encoded.Bytes(), 1, true
			}
			data = []byte("ERROR\nDiagnostic (escaped JSON)\n" + cliui.Escape(string(public)))
		}
	}
	writer := o.streams.Out
	if failure {
		writer = o.streams.Err
	}
	n, err := writer.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if failure {
			return 1 // stderr transport failure has priority; never retry it.
		}
		return o.failure(o.outputError("io_error", "Cannot write output."))
	}
	return exit
}

func (a *App) presentationInputs(name string) []presentation.InputHint {
	for _, command := range a.commands {
		if command.Name != name {
			continue
		}
		var inputs []presentation.InputHint
		for _, argument := range command.Arguments {
			rule, _ := inputRule(argument.Pattern, 0, 0, 0)
			inputs = append(inputs, presentation.InputHint{Name: argument.Name, Choices: patternChoices(argument.Pattern), Rule: rule})
		}
		for _, option := range command.Options {
			rule, _ := inputRule(option.Pattern, option.MinLength, option.MaxLength, 0)
			inputs = append(inputs, presentation.InputHint{Name: option.Name, Option: true, Choices: patternChoices(option.Pattern), Rule: rule})
		}
		return inputs
	}
	return nil
}
