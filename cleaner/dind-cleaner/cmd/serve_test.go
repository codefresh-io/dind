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

func (steps *steps) add(step string) {
	steps.mu.Lock()
	steps.list = append(steps.list, step)
	steps.mu.Unlock()
	steps.seen <- step
}

func (steps *steps) get() []string {
	steps.mu.Lock()
	defer steps.mu.Unlock()
	return slices.Clone(steps.list)
}

func (steps *steps) await(t *testing.T, step string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case got := <-steps.seen:
			if got == step {
				return
			}
		case <-timeout:
			t.Fatalf("no %q step within 5s; steps so far %q", step, steps.get())
		}
	}
}

const shutdownTimeout = time.Minute

type fakeLifecycle struct {
	steps   *steps
	startup func(context.Context) error
	tick    func(context.Context)
}

func (fake fakeLifecycle) Startup(ctx context.Context, _ usage.Meta) error {
	fake.steps.add("startup")
	if fake.startup != nil {
		return fake.startup(ctx)
	}
	return nil
}

func (fake fakeLifecycle) Tick(ctx context.Context) {
	fake.steps.add("tick")
	if fake.tick != nil {
		fake.tick(ctx)
	}
}

// Shutdown records whether it got a live context with the shutdown deadline.
func (fake fakeLifecycle) Shutdown(ctx context.Context) {
	deadline, ok := ctx.Deadline()
	switch {
	case ctx.Err() != nil:
		fake.steps.add("shutdown with a context that is already done")
	case !ok || time.Until(deadline) > shutdownTimeout:
		fake.steps.add("shutdown without the shutdown deadline")
	default:
		fake.steps.add("shutdown")
	}
}

func serveAsync(ctx context.Context, fake fakeLifecycle, track func(ready func()), ticks <-chan time.Time) <-chan error {
	result := make(chan error, 1)
	go func() {
		result <- serve(ctx, fake, track, usage.Meta{}, ticks, shutdownTimeout)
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
	steps := newSteps()
	release := make(chan struct{})
	track := func(ready func()) {
		steps.add("tracker started")
		<-release
		steps.add("catch-up complete")
		ready()
	}
	ctx, terminate := context.WithCancel(context.Background())
	defer terminate()
	ticks := make(chan time.Time)
	result := serveAsync(ctx, fakeLifecycle{steps: steps}, track, ticks)

	steps.await(t, "tracker started")
	time.Sleep(50 * time.Millisecond)
	if got := steps.get(); !slices.Equal(got, []string{"tracker started"}) {
		t.Fatalf("steps before the catch-up completed = %q, want only the tracker started", got)
	}
	close(release)
	steps.await(t, "tick")
	ticks <- time.Now()
	steps.await(t, "tick")
	terminate()

	if err := awaitResult(t, result); err != nil {
		t.Errorf("serve = %v, want nil", err)
	}
	want := []string{"tracker started", "catch-up complete", "startup", "tick", "tick", "shutdown"}
	if got := steps.get(); !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q", got, want)
	}
}

func TestServeTerminatedDuringTheCatchUp(t *testing.T) {
	steps := newSteps()
	track := func(func()) { steps.add("tracker started") }
	ctx, terminate := context.WithCancel(context.Background())
	defer terminate()
	result := serveAsync(ctx, fakeLifecycle{steps: steps}, track, nil)

	steps.await(t, "tracker started")
	terminate()

	if err := awaitResult(t, result); err != nil {
		t.Errorf("serve = %v, want nil", err)
	}
	if got, want := steps.get(), []string{"tracker started", "shutdown"}; !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q: no startup routine and no tick", got, want)
	}
}

func TestServeAbandonsARemovalInFlightAndStillShutsDown(t *testing.T) {
	steps := newSteps()
	ctx, terminate := context.WithCancel(context.Background())
	defer terminate()
	fake := fakeLifecycle{steps: steps, tick: func(ctx context.Context) {
		<-ctx.Done()
		steps.add("removal abandoned")
	}}
	result := serveAsync(ctx, fake, caughtUp, nil)

	steps.await(t, "tick")
	terminate()

	if err := awaitResult(t, result); err != nil {
		t.Errorf("serve = %v, want nil", err)
	}
	if got, want := steps.get(), []string{"startup", "tick", "removal abandoned", "shutdown"}; !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q", got, want)
	}
}

func TestServeTerminatedDuringStartup(t *testing.T) {
	steps := newSteps()
	ctx, terminate := context.WithCancel(context.Background())
	defer terminate()
	fake := fakeLifecycle{steps: steps, startup: func(ctx context.Context) error {
		terminate()
		return ctx.Err()
	}}

	if err := awaitResult(t, serveAsync(ctx, fake, caughtUp, nil)); err != nil {
		t.Errorf("serve = %v, want nil", err)
	}
	if got, want := steps.get(), []string{"startup", "shutdown"}; !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q: no tick", got, want)
	}
}

func TestServeReturnsAStartupFailure(t *testing.T) {
	steps := newSteps()
	failure := errors.New("docker is down")
	fake := fakeLifecycle{steps: steps, startup: func(context.Context) error { return failure }}

	if err := awaitResult(t, serveAsync(context.Background(), fake, caughtUp, nil)); !errors.Is(err, failure) {
		t.Errorf("serve = %v, want %v", err, failure)
	}
	if got, want := steps.get(), []string{"startup"}; !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q: no tick and no shutdown", got, want)
	}
}
