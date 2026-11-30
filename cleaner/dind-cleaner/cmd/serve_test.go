package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

type steps struct {
	mu   sync.Mutex
	list []string
	seen chan string
}

func newSteps() *steps { return &steps{seen: make(chan string, 100)} }

func (s *steps) add(step string) {
	s.mu.Lock()
	s.list = append(s.list, step)
	s.mu.Unlock()
	s.seen <- step
}

func (s *steps) get() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.list)
}

func (s *steps) await(t *testing.T, step string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case got := <-s.seen:
			if got == step {
				return
			}
		case <-timeout:
			t.Fatalf("no %q step within 5s; steps so far %q", step, s.get())
		}
	}
}

const shutdownTimeout = time.Minute

type fakeLifecycle struct {
	s       *steps
	startup func(context.Context) error
	tick    func(context.Context)
}

func (f fakeLifecycle) Startup(ctx context.Context, _ usage.Meta) error {
	f.s.add("startup")
	if f.startup != nil {
		return f.startup(ctx)
	}
	return nil
}

func (f fakeLifecycle) Tick(ctx context.Context) {
	f.s.add("tick")
	if f.tick != nil {
		f.tick(ctx)
	}
}

// Shutdown records whether it got a live context with the shutdown deadline.
func (f fakeLifecycle) Shutdown(ctx context.Context) {
	deadline, ok := ctx.Deadline()
	switch {
	case ctx.Err() != nil:
		f.s.add("shutdown with a context that is already done")
	case !ok || time.Until(deadline) > shutdownTimeout:
		f.s.add("shutdown without the shutdown deadline")
	default:
		f.s.add("shutdown")
	}
}

func serveAsync(ctx context.Context, m fakeLifecycle, track func(ready func()), ticks <-chan time.Time) <-chan error {
	result := make(chan error, 1)
	go func() {
		result <- serve(ctx, m, track, usage.Meta{}, ticks, shutdownTimeout)
	}()
	return result
}

func awaitResult(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return within 5s")
		return nil
	}
}

func caughtUp(ready func()) { ready() }

func TestServeWaitsForTheCatchUpBeforeStartup(t *testing.T) {
	s := newSteps()
	release := make(chan struct{})
	track := func(ready func()) {
		s.add("tracker started")
		<-release
		s.add("catch-up complete")
		ready()
	}
	ctx, terminate := context.WithCancel(context.Background())
	defer terminate()
	ticks := make(chan time.Time)
	result := serveAsync(ctx, fakeLifecycle{s: s}, track, ticks)

	s.await(t, "tracker started")
	time.Sleep(50 * time.Millisecond)
	if got := s.get(); !slices.Equal(got, []string{"tracker started"}) {
		t.Fatalf("steps before the catch-up completed = %q, want only the tracker started", got)
	}
	close(release)
	s.await(t, "tick")
	ticks <- time.Now()
	s.await(t, "tick")
	terminate()

	if err := awaitResult(t, result); err != nil {
		t.Errorf("serve = %v, want nil", err)
	}
	want := []string{"tracker started", "catch-up complete", "startup", "tick", "tick", "shutdown"}
	if got := s.get(); !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q", got, want)
	}
}

func TestServeTerminatedDuringTheCatchUp(t *testing.T) {
	s := newSteps()
	track := func(func()) { s.add("tracker started") }
	ctx, terminate := context.WithCancel(context.Background())
	defer terminate()
	result := serveAsync(ctx, fakeLifecycle{s: s}, track, nil)

	s.await(t, "tracker started")
	terminate()

	if err := awaitResult(t, result); err != nil {
		t.Errorf("serve = %v, want nil", err)
	}
	if got, want := s.get(), []string{"tracker started", "shutdown"}; !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q: no startup routine and no tick", got, want)
	}
}

func TestServeAbandonsARemovalInFlightAndStillShutsDown(t *testing.T) {
	s := newSteps()
	ctx, terminate := context.WithCancel(context.Background())
	defer terminate()
	m := fakeLifecycle{s: s, tick: func(ctx context.Context) {
		<-ctx.Done()
		s.add("removal abandoned")
	}}
	result := serveAsync(ctx, m, caughtUp, nil)

	s.await(t, "tick")
	terminate()

	if err := awaitResult(t, result); err != nil {
		t.Errorf("serve = %v, want nil", err)
	}
	if got, want := s.get(), []string{"startup", "tick", "removal abandoned", "shutdown"}; !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q", got, want)
	}
}

func TestServeTerminatedDuringStartup(t *testing.T) {
	s := newSteps()
	ctx, terminate := context.WithCancel(context.Background())
	defer terminate()
	m := fakeLifecycle{s: s, startup: func(ctx context.Context) error {
		terminate()
		return ctx.Err()
	}}

	if err := awaitResult(t, serveAsync(ctx, m, caughtUp, nil)); err != nil {
		t.Errorf("serve = %v, want nil", err)
	}
	if got, want := s.get(), []string{"startup", "shutdown"}; !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q: no tick", got, want)
	}
}

func TestServeReturnsAStartupFailure(t *testing.T) {
	s := newSteps()
	failure := errors.New("docker is down")
	m := fakeLifecycle{s: s, startup: func(context.Context) error { return failure }}

	if err := awaitResult(t, serveAsync(context.Background(), m, caughtUp, nil)); !errors.Is(err, failure) {
		t.Errorf("serve = %v, want %v", err, failure)
	}
	if got, want := s.get(), []string{"startup"}; !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q: no tick and no shutdown", got, want)
	}
}
