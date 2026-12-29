package progress

import (
	"context"
	"time"
)

// Timing is internal instrumentation. Stage names are fixed labels, never
// paths, profile names, request bodies or credentials.
type Timing struct {
	Stage    string
	Duration time.Duration
	Canceled bool
}

type timingKey struct{}

func WithTimingObserver(ctx context.Context, observe func(Timing)) context.Context {
	return context.WithValue(ctx, timingKey{}, observe)
}

// Measure has no clock reads on the uninstrumented path. Callers end each
// measurement exactly once, including errors and cancellation.
func Measure(ctx context.Context, stage string) func() {
	observe, _ := ctx.Value(timingKey{}).(func(Timing))
	if observe == nil {
		return func() {}
	}
	start := time.Now()
	return func() { observe(Timing{Stage: stage, Duration: time.Since(start), Canceled: ctx.Err() != nil}) }
}
