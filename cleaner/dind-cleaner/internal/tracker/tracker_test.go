package tracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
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

func apply(ctx context.Context, log *usage.Log, resolver Resolver, event docker.Event) (bool, error) {
	return New(Options{}, Deps{Resolver: resolver, Usage: log}).apply(ctx, event)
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
			wake, err := apply(ctx, l, newResolver(), tc.ev)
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
		if _, err := apply(ctx, l, r, ev("image", "tag", "sha256:xyz")); err != nil {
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
		if _, err := apply(ctx, l, newResolver(), ev("image", "delete", "sha256:img")); err != nil {
			t.Fatal(err)
		}
		if _, err := apply(ctx, l, newResolver(), ev("volume", "destroy", "v")); err != nil {
			t.Fatal(err)
		}
		if v := l.View(); len(v.Images) != 0 || len(v.Volumes) != 0 {
			t.Fatalf("view = %+v", v)
		}
	})

	for _, action := range []string{"die", "destroy"} {
		t.Run("container "+action+" wakes", func(t *testing.T) {
			l := usage.New()
			wake, err := apply(ctx, l, newResolver(), ev("container", action, "c1"))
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
			wake, err := apply(ctx, l, newResolver(), e)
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
	wake, err := apply(ctx, l, newResolver(), e)
	if err != nil || wake {
		t.Fatalf("wake=%v err=%v", wake, err)
	}
	if !l.View().Images["sha256:alp"].Equal(t0) {
		t.Fatalf("images = %v", l.View().Images)
	}

	l = usage.New()
	e.Image = "missing:1"
	if _, err := apply(ctx, l, newResolver(), e); err == nil {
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
	if _, err := apply(context.Background(), l, timeoutResolver{newResolver()}, e); err != nil {
		t.Fatal(err)
	}
	if !l.View().Images["sha256:alp"].Equal(t0) {
		t.Fatalf("images = %v", l.View().Images)
	}

	e.Image = "missing:1"
	l = usage.New()
	_, err := apply(context.Background(), l, timeoutResolver{newResolver()}, e)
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

type scriptedReplay struct {
	events []docker.Event
	err    error
}

type window struct{ since, until time.Time }

const (
	volumeStream    = "volume"
	containerStream = "container,image"
)

// fakeSource serves the scripted streams to each live stream separately: the
// nth connection of a stream gets the nth script, with only the events of
// that stream's types.
type fakeSource struct {
	mu      sync.Mutex
	since   map[string][]time.Time
	streams []scriptedStream
	calls   chan struct{}
	windows []window
	replays []scriptedReplay
	// replayErr, when set, fails every replay after the scripted ones.
	replayErr error
}

func newSource(streams ...scriptedStream) *fakeSource {
	return &fakeSource{since: map[string][]time.Time{}, streams: streams, calls: make(chan struct{}, 100)}
}

func (s *fakeSource) Replay(_ context.Context, since, until time.Time) ([]docker.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.windows)
	s.windows = append(s.windows, window{since, until})
	if n < len(s.replays) {
		return s.replays[n].events, s.replays[n].err
	}
	return nil, s.replayErr
}

func (s *fakeSource) replayed() []window {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]window(nil), s.windows...)
}

func (s *fakeSource) Events(ctx context.Context, since time.Time, types ...string) (<-chan docker.Event, <-chan error) {
	stream := strings.Join(types, ",")
	s.mu.Lock()
	n := len(s.since[stream])
	s.since[stream] = append(s.since[stream], since)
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
			if !slices.Contains(types, e.Type) {
				continue
			}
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

func (s *fakeSource) sinces(stream string) []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.since[stream])
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// replayEnd is the time the fake clock reports, so the end of every catch-up.
var replayEnd = t0.Add(-30 * time.Minute)

func options(since time.Time, retry time.Duration, wake func()) Options {
	return Options{
		PodStart:      since,
		Covered:       since,
		RetryInterval: retry,
		Ready:         func() {},
		Wake:          wake,
	}
}

func runAsync(ctx context.Context, src Source, l *usage.Log, r Resolver, o Options) <-chan struct{} {
	return runAsyncLogging(ctx, src, l, r, o, discard())
}

func runAsyncLogging(ctx context.Context, src Source, l *usage.Log, r Resolver, o Options, logger *slog.Logger) <-chan struct{} {
	tracker := New(o, Deps{
		Source:   src,
		Resolver: r,
		Usage:    l,
		Logger:   logger,
		Now:      func() time.Time { return replayEnd },
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tracker.Run(ctx)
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
	done := runAsync(ctx, src, l, newResolver(), options(s0, 10*time.Millisecond, func() {}))

	waitFor(t, func() bool { v := l.View(); return len(v.Volumes) == 2 })
	v := l.View()
	if !v.Volumes["a"].Equal(t1) || !v.Volumes["b"].Equal(t2) {
		t.Fatalf("volumes = %v", v.Volumes)
	}
	cancel()
	waitDone(t, done)
	got := src.sinces(volumeStream)
	if len(got) != 2 || !got[0].Equal(replayEnd) || !got[1].Equal(t1) {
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
	done := runAsync(ctx, src, usage.New(), newResolver(), options(t0, 5*time.Millisecond, func() {}))
	waitFor(t, func() bool { return len(src.sinces(volumeStream)) == 2 })
	cancel()
	waitDone(t, done)
	if got := src.sinces(volumeStream); !got[1].Equal(t1) {
		t.Fatalf("since values = %v", got)
	}
}

func TestRunKeepsStreamAfterApplyError(t *testing.T) {
	src := newSource(scriptedStream{events: []docker.Event{
		{Type: "container", Action: "create", ID: "gone", Image: "missing:1", Time: t0},
		{Type: "image", Action: "tag", ID: "sha256:img", Time: t0.Add(time.Second)},
	}, block: true})
	l := usage.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, l, newResolver(), options(t0, time.Hour, func() {}))
	waitFor(t, func() bool { return len(l.View().Images) == 1 })
	if n := len(src.sinces(containerStream)); n != 1 {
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
	done := runAsync(ctx, src, l, newResolver(), options(t0, time.Hour, func() { mu.Lock(); wakes++; mu.Unlock() }))
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return wakes > 0 && len(l.View().Volumes) == 1
	})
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
	done := runAsync(ctx, src, usage.New(), newResolver(), options(t0, time.Hour, func() {}))
	for range liveStreams {
		<-src.calls
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	waitDone(t, done)
	for _, stream := range []string{volumeStream, containerStream} {
		if n := len(src.sinces(stream)); n != 1 {
			t.Fatalf("Events called %d times for %s", n, stream)
		}
	}
}

func TestRunReturnsWhenCancelledWhileStreaming(t *testing.T) {
	src := newSource(scriptedStream{block: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, usage.New(), newResolver(), options(t0, time.Hour, func() {}))
	<-src.calls
	cancel()
	waitDone(t, done)
}

type blockingResolver struct {
	*fakeResolver
	inspecting chan struct{}
	release    chan struct{}
}

func (r blockingResolver) ContainerImage(ctx context.Context, id string) (string, error) {
	r.inspecting <- struct{}{}
	select {
	case <-r.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return r.fakeResolver.ContainerImage(ctx, id)
}

func TestVolumeEventsDoNotWaitForAContainerInspect(t *testing.T) {
	mounted := t0.Add(time.Second)
	src := newSource(scriptedStream{events: []docker.Event{
		{Type: "container", Action: "start", ID: "c1", Time: t0},
		{Type: "volume", Action: "mount", ID: "work", Time: mounted},
	}, block: true})
	r := blockingResolver{newResolver(), make(chan struct{}, 1), make(chan struct{})}
	l := usage.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, l, r, options(t0, time.Hour, func() {}))

	<-r.inspecting
	waitFor(t, func() bool { return l.View().Volumes["work"].Equal(mounted) })
	if images := l.View().Images; len(images) != 0 {
		t.Errorf("images = %v while the inspect is still blocked, want none", images)
	}
	close(r.release)
	waitFor(t, func() bool { return l.View().Images["sha256:img"].Equal(t0) })
	cancel()
	waitDone(t, done)
}

type readiness struct {
	mu    sync.Mutex
	calls int
	views []usage.View
	l     *usage.Log
}

func (r *readiness) ready() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.views = append(r.views, r.l.View())
}

func (r *readiness) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func TestCatchUpAppliesReplayBeforeReady(t *testing.T) {
	podStart := t0.Add(-time.Hour)
	src := newSource()
	src.replays = []scriptedReplay{{events: []docker.Event{
		{Type: "network", Action: "create", ID: "n1", Time: podStart.Add(time.Minute)},
		{Type: "volume", Action: "mount", ID: "work", Time: podStart.Add(2 * time.Minute)},
		{Type: "container", Action: "create", ID: "c1", Time: podStart.Add(3 * time.Minute)},
	}}}
	l := usage.New()
	rd := &readiness{l: l}
	o := options(podStart, time.Hour, func() {})
	o.Ready = rd.ready
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, l, newResolver(), o)

	for range liveStreams {
		<-src.calls
	}
	cancel()
	waitDone(t, done)
	if rd.count() != 1 {
		t.Fatalf("Ready called %d times, want 1", rd.count())
	}
	v := rd.views[0]
	if !v.Volumes["work"].Equal(podStart.Add(2*time.Minute)) || !v.Images["sha256:img"].Equal(podStart.Add(3*time.Minute)) {
		t.Errorf("log at Ready = %+v, want volume work and image sha256:img from the replay", v)
	}
	if got := src.replayed(); len(got) != 1 || !got[0].since.Equal(podStart) || !got[0].until.Equal(replayEnd) {
		t.Errorf("replays = %v, want one from the pod start %s to %s", got, podStart, replayEnd)
	}
	for _, stream := range []string{volumeStream, containerStream} {
		if got := src.sinces(stream); len(got) != 1 || !got[0].Equal(replayEnd) {
			t.Errorf("live %s stream since = %v, want the end of the replay %s", stream, got, replayEnd)
		}
	}
}

func TestCatchUpRetriesUntilReplaySucceeds(t *testing.T) {
	src := newSource()
	src.replays = []scriptedReplay{
		{err: errors.New("boom")},
		{err: context.DeadlineExceeded},
		{events: []docker.Event{{Type: "volume", Action: "create", ID: "v", Time: t0}}},
	}
	l := usage.New()
	rd := &readiness{l: l}
	o := options(t0.Add(-time.Hour), time.Millisecond, func() {})
	o.Ready = rd.ready
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, l, newResolver(), o)

	<-src.calls
	if n := len(src.replayed()); n != 3 {
		t.Errorf("replays before the live stream = %d, want 3", n)
	}
	cancel()
	waitDone(t, done)
	if rd.count() != 1 || !rd.views[0].Volumes["v"].Equal(t0) {
		t.Errorf("Ready called %d times with views %+v, want once with volume v", rd.count(), rd.views)
	}
}

func TestFailingCatchUpDoesNotSignalReady(t *testing.T) {
	src := newSource()
	src.replayErr = errors.New("boom")
	rd := &readiness{l: usage.New()}
	o := options(t0, time.Millisecond, func() {})
	o.Ready = rd.ready
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, usage.New(), newResolver(), o)

	waitFor(t, func() bool { return len(src.replayed()) >= 5 })
	cancel()
	waitDone(t, done)
	if n := len(src.replayed()); n < 5 {
		t.Errorf("replays = %d, want at least 5", n)
	}
	if rd.count() != 0 {
		t.Errorf("Ready called %d times, want 0", rd.count())
	}
	if n := len(src.sinces(volumeStream)) + len(src.sinces(containerStream)); n != 0 {
		t.Errorf("live streams opened %d times, want 0", n)
	}
}

func TestReadyIsSignalledOnceAcrossReconnects(t *testing.T) {
	src := newSource(scriptedStream{err: errors.New("boom")}, scriptedStream{err: errors.New("boom")}, scriptedStream{block: true})
	rd := &readiness{l: usage.New()}
	o := options(t0, time.Millisecond, func() {})
	o.Ready = rd.ready
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, src, usage.New(), newResolver(), o)

	waitFor(t, func() bool { return len(src.sinces(volumeStream)) == 3 })
	cancel()
	waitDone(t, done)
	if n := len(src.replayed()); n != 1 {
		t.Errorf("replays = %d, want 1: a reconnect does not replay again", n)
	}
	if rd.count() != 1 {
		t.Errorf("Ready called %d times, want 1", rd.count())
	}
}

func TestCatchUpWarnsWhenTheWindowIsLost(t *testing.T) {
	covered := t0
	full := func(oldest time.Time) []docker.Event {
		events := make([]docker.Event, dockerEventBuffer)
		for i := range events {
			events[i] = docker.Event{Type: "network", Action: "connect", ID: "n", Time: oldest.Add(time.Duration(dockerEventBuffer-i) * time.Millisecond)}
		}
		events[len(events)/2].Time = oldest
		return events
	}
	for _, tc := range []struct {
		name   string
		events []docker.Event
		warn   bool
	}{
		{"full replay with a gap", full(covered.Add(time.Second)), true},
		{"full replay without a gap", full(covered), false},
		{"short replay", full(covered.Add(time.Second))[1:], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			src := newSource()
			src.replays = []scriptedReplay{{events: tc.events}}
			o := options(t0.Add(-time.Hour), time.Hour, func() {})
			o.Covered = covered
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := runAsyncLogging(ctx, src, usage.New(), newResolver(), o, slog.New(slog.NewTextHandler(&buf, nil)))
			<-src.calls
			cancel()
			waitDone(t, done)

			got := strings.Count(buf.String(), "were not replayed")
			if want := map[bool]int{true: 1, false: 0}[tc.warn]; got != want {
				t.Fatalf("warnings = %d, want %d; log:\n%s", got, want, buf.String())
			}
			if tc.warn {
				for _, field := range []string{
					"covered=" + covered.Format(time.RFC3339Nano),
					"oldest_replayed=" + covered.Add(time.Second).Format(time.RFC3339Nano),
				} {
					if !strings.Contains(buf.String(), field) {
						t.Errorf("the warning has no %s:\n%s", field, buf.String())
					}
				}
			}
		})
	}
}
