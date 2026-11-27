package main

import (
	"context"
	"io"
	"log/slog"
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

type fakeLifecycle struct{ s *steps }

func (f fakeLifecycle) Startup(context.Context, usage.Meta) error {
	f.s.add("startup")
	return nil
}
func (f fakeLifecycle) Tick(context.Context)     { f.s.add("tick") }
func (f fakeLifecycle) Shutdown(context.Context) { f.s.add("shutdown") }

func serveAsync(s *steps, track func(ready func()), term <-chan struct{}, ticks <-chan time.Time) <-chan int {
	code := make(chan int, 1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() {
		code <- serve(context.Background(), fakeLifecycle{s}, track, usage.Meta{}, term, ticks, logger)
	}()
	return code
}

func awaitCode(t *testing.T, code <-chan int) int {
	t.Helper()
	select {
	case c := <-code:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return within 5s")
		return 0
	}
}

func TestServeWaitsForTheCatchUpBeforeStartup(t *testing.T) {
	s := newSteps()
	release := make(chan struct{})
	track := func(ready func()) {
		s.add("tracker started")
		<-release
		s.add("catch-up complete")
		ready()
		ready()
	}
	term := make(chan struct{})
	ticks := make(chan time.Time)
	code := serveAsync(s, track, term, ticks)

	s.await(t, "tracker started")
	time.Sleep(50 * time.Millisecond)
	if got := s.get(); !slices.Equal(got, []string{"tracker started"}) {
		t.Fatalf("steps before the catch-up completed = %q, want only the tracker started", got)
	}
	close(release)
	s.await(t, "tick")
	ticks <- time.Now()
	s.await(t, "tick")
	close(term)

	if c := awaitCode(t, code); c != 0 {
		t.Errorf("serve = %d, want 0", c)
	}
	want := []string{"tracker started", "catch-up complete", "startup", "tick", "tick", "shutdown"}
	if got := s.get(); !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q", got, want)
	}
}

func TestServeTerminatedDuringTheCatchUp(t *testing.T) {
	s := newSteps()
	track := func(func()) { s.add("tracker started") }
	term := make(chan struct{})
	code := serveAsync(s, track, term, nil)

	s.await(t, "tracker started")
	close(term)

	if c := awaitCode(t, code); c != 0 {
		t.Errorf("serve = %d, want 0", c)
	}
	if got, want := s.get(), []string{"tracker started", "shutdown"}; !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q: no startup routine and no tick", got, want)
	}
}
