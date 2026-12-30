package valuetransfer

import (
	"context"
	"errors"

	"github.com/jinyongp/devtools/internal/valuesync"
)

// Guide asks a person for what the first transfer of an environment needs.
// Without one, everything missing is an error that names it.
type Guide interface {
	// SignIn lets the person sign in to host after failure.
	SignIn(ctx context.Context, host string, failure *valuesync.Failure) error
	// Choose returns the project and environment to link. Place holds what was
	// already given, and projects are those that fit it.
	Choose(ctx context.Context, host string, projects []valuesync.Project, place Place) (valuesync.Project, string, error)
}

func signIn(ctx context.Context, provider valuesync.Source, guide Guide, host string) (string, error) {
	found, err := provider.SignIn(ctx, host)
	failure := loginFailure(err)
	if guide == nil || failure == nil {
		return found, err
	}
	if err = guide.SignIn(ctx, host, failure); err != nil {
		return "", err
	}
	found, err = provider.SignIn(ctx, host)
	if failure = loginFailure(err); failure != nil {
		failure.Reason = valuesync.LoginNotCompleted
	}
	return found, err
}

func loginFailure(err error) *valuesync.Failure {
	var failure *valuesync.Failure
	if errors.As(err, &failure) && failure.Code == valuesync.LoginRequired {
		return failure
	}
	return nil
}
