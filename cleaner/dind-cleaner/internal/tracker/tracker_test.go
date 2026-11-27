package tracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/docker"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

var t0 = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

type fakeResolver struct {
	mu            sync.Mutex
	containers    map[string]string
	images        map[string]string
	imageIDCalled int
}

func (f *fakeResolver) ContainerImage(_ context.Context, id string) (string, error) {
	if img, ok := f.containers[id]; ok {
		return img, nil
	}
	return "", fmt.Errorf("container %s: %w", id, notFound{})
}

func (f *fakeResolver) ImageID(_ context.Context, ref string) (string, error) {
	f.mu.Lock()
	f.imageIDCalled++
	f.mu.Unlock()
	if id, ok := f.images[ref]; ok {
		return id, nil
	}
	return "", fmt.Errorf("image %s: %w", ref, notFound{})
}

type notFound struct{}

func (notFound) Error() string { return "not found" }
func (notFound) NotFound()     {}

func newResolver() *fakeResolver {
	return &fakeResolver{
		containers: map[string]string{"c1": "sha256:img"},
		images:     map[string]string{"alpine:3.20": "sha256:alp"},
	}
}

func ev(typ, action, id string) docker.Event {
	return docker.Event{Type: typ, Action: action, ID: id, Time: t0}
}

func TestApply(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		ev         docker.Event
		image, vol string
	}{
		{"container create", ev("container", "create", "c1"), "sha256:img", ""},
		{"container start", ev("container", "start", "c1"), "sha256:img", ""},
		{"image pull", ev("image", "pull", "alpine:3.20"), "sha256:alp", ""},
		{"image tag by name", ev("image", "tag", "alpine:3.20"), "sha256:alp", ""},
		{"image load", ev("image", "load", "alpine:3.20"), "sha256:alp", ""},
		{"image import", ev("image", "import", "alpine:3.20"), "sha256:alp", ""},
		{"image push", ev("image", "push", "alpine:3.20"), "sha256:alp", ""},
		{"image save", ev("image", "save", "alpine:3.20"), "sha256:alp", ""},
		{"volume create", ev("volume", "create", "v"), "", "v"},
		{"volume mount", ev("volume", "mount", "v"), "", "v"},
		{"volume unmount", ev("volume", "unmount", "v"), "", "v"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := usage.New()
			wake, err := Apply(ctx, l, newResolver(), tc.ev)
			if err != nil || wake {
				t.Fatalf("wake=%v err=%v", wake, err)
			}
			v := l.View()
			if tc.image != "" {
				if len(v.Images) != 1 || !v.Images[tc.image].Equal(t0) {
					t.Fatalf("images = %v", v.Images)
				}
			} else if len(v.Images) != 0 {
				t.Fatalf("images = %v", v.Images)
			}
			if tc.vol != "" {
				if len(v.Volumes) != 1 || !v.Volumes[tc.vol].Equal(t0) {
					t.Fatalf("volumes = %v", v.Volumes)
				}
			} else if len(v.Volumes) != 0 {
				t.Fatalf("volumes = %v", v.Volumes)
			}
		})
	}

	t.Run("image tag by ID skips resolution", func(t *testing.T) {
		l := usage.New()
		r := newResolver()
		if _, err := Apply(ctx, l, r, ev("image", "tag", "sha256:xyz")); err != nil {
			t.Fatal(err)
		}
		if !l.View().Images["sha256:xyz"].Equal(t0) || r.imageIDCalled != 0 {
			t.Fatalf("images = %v, ImageID calls = %d", l.View().Images, r.imageIDCalled)
		}
	})

	t.Run("deletes drop entries", func(t *testing.T) {
		l := usage.New()
		l.TouchImage("sha256:img", t0)
		l.TouchVolume("v", t0)
		if _, err := Apply(ctx, l, newResolver(), ev("image", "delete", "sha256:img")); err != nil {
			t.Fatal(err)
		}
		if _, err := Apply(ctx, l, newResolver(), ev("volume", "destroy", "v")); err != nil {
			t.Fatal(err)
		}
		if v := l.View(); len(v.Images) != 0 || len(v.Volumes) != 0 {
			t.Fatalf("view = %+v", v)
		}
	})

	for _, action := range []string{"die", "destroy"} {
		t.Run("container "+action+" wakes", func(t *testing.T) {
			l := usage.New()
			wake, err := Apply(ctx, l, newResolver(), ev("container", action, "c1"))
			if err != nil || !wake {
				t.Fatalf("wake=%v err=%v", wake, err)
			}
			if v := l.View(); len(v.Images) != 0 || len(v.Volumes) != 0 {
				t.Fatalf("view = %+v", v)
			}
		})
	}

	for _, e := range []docker.Event{
		ev("image", "untag", "sha256:img"),
		ev("container", "attach", "c1"),
		ev("network", "connect", "n1"),
	} {
		t.Run(e.Type+" "+e.Action+" ignored", func(t *testing.T) {
			l := usage.New()
			wake, err := Apply(ctx, l, newResolver(), e)
			if err != nil || wake {
				t.Fatalf("wake=%v err=%v", wake, err)
			}
			if v := l.View(); len(v.Images) != 0 || len(v.Volumes) != 0 {
				t.Fatalf("view = %+v", v)
			}
		})
	}
}

func TestApplyContainerGoneFallsBackToImageName(t *testing.T) {
	ctx := context.Background()
	e := ev("container", "create", "c2")
	e.Image = "alpine:3.20"

	l := usage.New()
	wake, err := Apply(ctx, l, newResolver(), e)
	if err != nil || wake {
		t.Fatalf("wake=%v err=%v", wake, err)
	}
	if !l.View().Images["sha256:alp"].Equal(t0) {
		t.Fatalf("images = %v", l.View().Images)
	}

	l = usage.New()
	e.Image = "missing:1"
	if _, err := Apply(ctx, l, newResolver(), e); err == nil {
		t.Fatal("expected an error")
	}
	if v := l.View(); len(v.Images) != 0 {
		t.Fatalf("images = %v", v.Images)
	}
}

func TestApplyContainerInspectFailureFallsBackToImageName(t *testing.T) {
	e := ev("container", "start", "c1")
	e.Image = "alpine:3.20"
	l := usage.New()
	if _, err := Apply(context.Background(), l, timeoutResolver{newResolver()}, e); err != nil {
		t.Fatal(err)
	}
	if !l.View().Images["sha256:alp"].Equal(t0) {
		t.Fatalf("images = %v", l.View().Images)
	}

	e.Image = "missing:1"
	l = usage.New()
	_, err := Apply(context.Background(), l, timeoutResolver{newResolver()}, e)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, notFound{}) {
		t.Fatalf("err = %v, want both failures", err)
	}
	if len(l.View().Images) != 0 {
		t.Fatalf("images = %v", l.View().Images)
	}
}

type timeoutResolver struct{ *fakeResolver }

func (timeoutResolver) ContainerImage(context.Context, string) (string, error) {
	return "", context.DeadlineExceeded
}

type scriptedStream struct {
	events []docker.Event
	err    error
	block  bool
}

type fakeSource struct {
	mu      sync.Mutex
	since   []time.Time
	streams []scriptedStream
	calls   chan struct{}
}

func newSource(streams ...scriptedStream) *fakeSource {
	return &fakeSource{streams: streams, calls: make(chan struct{}, 100)}
}

func (s *fakeSource) Events(ctx context.Context, since time.Time) (<-chan docker.Event, <-chan error) {
	s.mu.Lock()
	n := len(s.since)
	s.since = append(s.since, since)
	var st scriptedStream
	if n < len(s.streams) {
		st = s.streams[n]
	} else {
		st = scriptedStream{block: true}
	}
	s.mu.Unlock()
	s.calls <- struct{}{}

	out := make(chan docker.Event)
	errs := make(chan error, 1)
	go func() {
		defer close(out)
		defer close(errs)
		for _, e := range st.events {
			select {
			case out <- e:
			case <-ctx.Done():
				return
			}
		}
		if st.block {
			<-ctx.Done()
			return
		}
		if st.err != nil {
			errs <- st.err
		}
	}()
	return out, errs
}

func (s *fakeSource) sinces() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.since...)
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func runAsync(ctx context.Context, src Source, l *usage.Log, r Resolver, wake func(), since time.Time, retry time.Duration) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, src, l, r, wake, since, retry, discard())
	}()
	return done
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestRunReconnectsFromLastEvent(t *testing.T) {
	s0, t1, t2 := t0.Add(-time.Hour), t0.Add(time.Minute), t0.Add(2*time.Minute)
	src := newSource(
		scriptedStream{events: []docker.Event{{Type: "volume", Action: "create", ID: "a", Time: t1}}, err: errors.New("boom")},
		scriptedStream{events: []docker.Event{{Type: "volume", Action: "create", ID: "b", Time: t2}}, block: true},
	)
	l := usage.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, l, newResolver(), func() {}, s0, 10*time.Millisecond)

	waitFor(t, func() bool { v := l.View(); return len(v.Volumes) == 2 })
	v := l.View()
	if !v.Volumes["a"].Equal(t1) || !v.Volumes["b"].Equal(t2) {
		t.Fatalf("volumes = %v", v.Volumes)
	}
	cancel()
	waitDone(t, done)
	got := src.sinces()
	if len(got) != 2 || !got[0].Equal(s0) || !got[1].Equal(t1) {
		t.Fatalf("since values = %v", got)
	}
}

func TestRunReconnectsWhenStreamClosesWithoutError(t *testing.T) {
	t1 := t0.Add(time.Minute)
	src := newSource(
		scriptedStream{events: []docker.Event{{Type: "volume", Action: "create", ID: "a", Time: t1}}},
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, usage.New(), newResolver(), func() {}, t0, 5*time.Millisecond)
	waitFor(t, func() bool { return len(src.sinces()) == 2 })
	cancel()
	waitDone(t, done)
	if got := src.sinces(); !got[1].Equal(t1) {
		t.Fatalf("since values = %v", got)
	}
}

func TestRunKeepsStreamAfterApplyError(t *testing.T) {
	src := newSource(scriptedStream{events: []docker.Event{
		{Type: "container", Action: "create", ID: "gone", Image: "missing:1", Time: t0},
		{Type: "volume", Action: "create", ID: "v", Time: t0.Add(time.Second)},
	}, block: true})
	l := usage.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, l, newResolver(), func() {}, t0, time.Hour)
	waitFor(t, func() bool { return len(l.View().Volumes) == 1 })
	if n := len(src.sinces()); n != 1 {
		t.Fatalf("Events called %d times", n)
	}
	cancel()
	waitDone(t, done)
}

func TestRunCallsWake(t *testing.T) {
	src := newSource(scriptedStream{events: []docker.Event{
		{Type: "container", Action: "die", ID: "c1", Time: t0},
		{Type: "volume", Action: "create", ID: "v", Time: t0},
	}, block: true})
	var mu sync.Mutex
	wakes := 0
	l := usage.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, l, newResolver(), func() { mu.Lock(); wakes++; mu.Unlock() }, t0, time.Hour)
	waitFor(t, func() bool { return len(l.View().Volumes) == 1 })
	cancel()
	waitDone(t, done)
	mu.Lock()
	defer mu.Unlock()
	if wakes != 1 {
		t.Fatalf("wake called %d times", wakes)
	}
}

func TestRunReturnsWhenCancelledDuringRetryWait(t *testing.T) {
	src := newSource(scriptedStream{err: errors.New("boom")})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, usage.New(), newResolver(), func() {}, t0, time.Hour)
	<-src.calls
	time.Sleep(20 * time.Millisecond)
	cancel()
	waitDone(t, done)
	if n := len(src.sinces()); n != 1 {
		t.Fatalf("Events called %d times", n)
	}
}

func TestRunReturnsWhenCancelledWhileStreaming(t *testing.T) {
	src := newSource(scriptedStream{block: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, usage.New(), newResolver(), func() {}, t0, time.Hour)
	<-src.calls
	cancel()
	waitDone(t, done)
}
