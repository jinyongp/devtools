package valuetransfer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/values"
	"github.com/jinyongp/devtools/internal/valuesync"
)

func limitedFor(wait time.Duration) error {
	return &valuesync.Failure{Code: valuesync.Unavailable, Reason: valuesync.RateLimited, RetryAfter: wait}
}

func numbered(count int) (keys []string) {
	for i := range count {
		keys = append(keys, fmt.Sprintf("K%02d", i))
	}
	return keys
}

// setAll stores the same value for every key.
func setAll(t *testing.T, store values.ModernStore, keys []string, value string) {
	t.Helper()
	edit(t, store, func(e *values.Editor) (bool, *protocol.Error) {
		for _, key := range keys {
			if _, failure := e.Set(values.Secret, key, "", value); failure != nil {
				return false, failure
			}
		}
		return true, nil
	})
}

// allow accepts this many changes and then limits requests until the caller
// waited and read again. It returns how often that happened.
func allow(p *fakeProvider, changes int) *int {
	left, waits := changes, 0
	p.onWrite = func(keys []string) (int, error) {
		if len(keys) > left {
			arrived := left
			left = 0
			return arrived, limitedFor(time.Millisecond)
		}
		left -= len(keys)
		return len(keys), nil
	}
	p.onRead = func() {
		if left == 0 {
			left, waits = changes, waits+1
		}
	}
	return &waits
}

func TestPushContinuesAfterTheRequestLimit(t *testing.T) {
	keys := numbered(50)
	store, p := newStore(t), newProvider(nil)
	records := func(want int) {
		t.Helper()
		if _, state := read(t, store, ""); len(state.Links) != 1 || len(state.Links[0].Records) != want {
			t.Errorf("links %+v, want %d records", state.Links, want)
		}
	}

	setAll(t, store, keys, "1")
	waits := allow(p, 12)
	result := push(t, store, p, PushRequest{Place: shop, All: true})
	if !result.Changed || len(result.Items) != 50 || len(p.values) != 50 || *waits != 4 {
		t.Errorf("added %d keys, reported %d, waited %d times", len(p.values), len(result.Items), *waits)
	}
	records(50)

	setAll(t, store, keys, "2")
	waits = allow(p, 12)
	push(t, store, p, PushRequest{})
	for key, value := range p.texts() {
		if value != "2" {
			t.Errorf("%s is %q", key, value)
		}
	}
	if *waits != 4 {
		t.Errorf("waited %d times", *waits)
	}
	records(50)

	for _, key := range keys {
		unset(t, store, key)
	}
	waits = allow(p, 12)
	push(t, store, p, PushRequest{Delete: keys})
	if len(p.values) != 0 || *waits != 4 {
		t.Errorf("left %d keys, waited %d times", len(p.values), *waits)
	}
	records(0)
}

func TestPushStopsWhenWaitingDoesNotHelp(t *testing.T) {
	store, p := newStore(t), newProvider(nil)
	setAll(t, store, numbered(30), "1")
	writes, accepted := 0, 0
	p.onWrite = func(keys []string) (int, error) {
		if writes++; writes <= accepted {
			return len(keys), nil
		}
		return 0, limitedFor(time.Millisecond)
	}
	request := PushRequest{Place: shop, All: true}
	var located *RemoteError
	var limited *valuesync.Failure
	if _, err := Push(context.Background(), store, p, request); !errors.As(err, &located) || !errors.As(err, &limited) || limited.Reason != valuesync.RateLimited || writes != maxStalls+1 {
		t.Errorf("got %v after %d requests", err, writes)
	}
	writes, accepted = 0, 1
	var stopped *PushError
	if _, err := Push(context.Background(), store, p, request); !errors.As(err, &stopped) || !errors.As(err, &limited) || len(stopped.Done) != 20 || len(stopped.Pending) != 10 || len(stopped.Unknown) != 0 || writes != maxStalls+2 {
		t.Errorf("got %+v, %v after %d requests", stopped, err, writes)
	}
	// The provider names a time that is not worth waiting for.
	writes, accepted = 0, 0
	p.onWrite = func([]string) (int, error) { writes++; return 0, limitedFor(0) }
	if _, err := Push(context.Background(), store, p, request); !errors.As(err, &located) || writes != 1 {
		t.Errorf("got %v after %d requests", err, writes)
	}
}

// A wait gives others time to change a key that is not sent yet.
func TestPushKeepsWhatOthersChangeDuringAWait(t *testing.T) {
	keys := numbered(50)
	for name, tc := range map[string]struct {
		update bool
		change func(p *fakeProvider)
		theirs string
	}{
		"added":   {false, func(p *fakeProvider) { p.values["K49"] = valuesync.RemoteValue{Text: "theirs"} }, "theirs"},
		"updated": {true, func(p *fakeProvider) { p.values["K49"] = valuesync.RemoteValue{Text: "theirs"} }, "theirs"},
		"removed": {true, func(p *fakeProvider) { delete(p.values, "K49") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, p := newStore(t), newProvider(nil)
			setAll(t, store, keys, "1")
			request := PushRequest{Place: shop, All: true}
			if tc.update {
				push(t, store, p, request)
				setAll(t, store, keys, "2")
				request = PushRequest{}
			}
			allow(p, 30)
			write, changed := p.onWrite, false
			p.onWrite = func(sent []string) (int, error) {
				arrived, err := write(sent)
				if err != nil && !changed {
					changed = true
					tc.change(p)
				}
				return arrived, err
			}
			_, err := Push(context.Background(), store, p, request)
			var stopped *PushError
			if !errors.As(err, &stopped) || !errors.Is(err, valuesync.ErrMoved) || len(stopped.Done) != 30 || len(stopped.Pending) != 20 || len(stopped.Unknown) != 0 {
				t.Fatalf("got %+v, %v", stopped, err)
			}
			if got := p.values["K49"].Text; got != tc.theirs {
				t.Errorf("replaced the other change with %q", got)
			}
		})
	}
}

func TestWaitingForTheRequestLimitCanBeCanceled(t *testing.T) {
	store, p := newStore(t), newProvider(nil)
	setAll(t, store, numbered(50), "1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := 0
	p.onWrite = func(keys []string) (int, error) {
		if requests++; requests == 1 {
			return len(keys), nil
		}
		time.AfterFunc(20*time.Millisecond, cancel)
		return 5, limitedFor(time.Hour)
	}
	_, err := Push(ctx, store, p, PushRequest{Place: shop, All: true})
	var stopped *PushError
	if !errors.As(err, &stopped) || !errors.Is(err, context.Canceled) || len(stopped.Done) != 20 || len(stopped.Unknown) != 20 || len(stopped.Pending) != 10 {
		t.Fatalf("got %+v, %v", stopped, err)
	}
	if _, state := read(t, store, ""); len(state.Links[0].Records) != 20 {
		t.Errorf("%d records", len(state.Links[0].Records))
	}

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	p.onRead, p.readE = func() { time.AfterFunc(20*time.Millisecond, cancel) }, limitedFor(time.Hour)
	if _, err := Pull(ctx, store, p, PullRequest{}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

// limitedProjects refuses the first list of projects.
type limitedProjects struct{ *fakeProvider }

func (p limitedProjects) Projects(ctx context.Context, host string) ([]valuesync.Project, error) {
	projects, err := p.fakeProvider.Projects(ctx, host)
	if p.projErr != nil {
		p.projErr = nil
	}
	return projects, err
}

func TestReadingWaitsForTheRequestLimit(t *testing.T) {
	store, p := newStore(t), newProvider(map[string]string{"A": "1"})
	p.projErr, p.readE = limitedFor(time.Millisecond), limitedFor(time.Millisecond)
	reads := 0
	p.onRead = func() {
		if reads++; reads == 2 {
			p.readE = nil
		}
	}
	if _, err := Pull(context.Background(), store, limitedProjects{p}, PullRequest{Place: shop}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.calls, []string{"sign-in ", "projects", "projects", "read", "read"}) {
		t.Errorf("calls %q", p.calls)
	}
	reads, p.readE, p.calls = -10, limitedFor(time.Millisecond), nil
	var located *RemoteError
	if _, err := Pull(context.Background(), store, p, PullRequest{}); !errors.As(err, &located) || len(p.calls) != maxStalls+2 {
		t.Errorf("got %v after %q", err, p.calls)
	}
}
