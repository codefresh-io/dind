package tracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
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

func (resolver *fakeResolver) ContainerImage(_ context.Context, id string) (string, error) {
	if img, ok := resolver.containers[id]; ok {
		return img, nil
	}
	return "", fmt.Errorf("container %s: %w", id, notFound{})
}

func (resolver *fakeResolver) ImageID(_ context.Context, ref string) (string, error) {
	resolver.mu.Lock()
	resolver.imageIDCalled++
	resolver.mu.Unlock()
	if id, ok := resolver.images[ref]; ok {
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

func event(eventType, action, id string) docker.Event {
	return docker.Event{Type: eventType, Action: action, ID: id, Time: t0}
}

func apply(ctx context.Context, log *usage.Log, resolver Resolver, event docker.Event) (bool, error) {
	return New(Options{}, Deps{Resolver: resolver, Usage: log}).apply(ctx, event)
}

func TestApply(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		event      docker.Event
		image, vol string
	}{
		{"container create", event("container", "create", "c1"), "sha256:img", ""},
		{"container start", event("container", "start", "c1"), "sha256:img", ""},
		{"image pull", event("image", "pull", "alpine:3.20"), "sha256:alp", ""},
		{"image tag by name", event("image", "tag", "alpine:3.20"), "sha256:alp", ""},
		{"image load", event("image", "load", "alpine:3.20"), "sha256:alp", ""},
		{"image import", event("image", "import", "alpine:3.20"), "sha256:alp", ""},
		{"image push", event("image", "push", "alpine:3.20"), "sha256:alp", ""},
		{"image save", event("image", "save", "alpine:3.20"), "sha256:alp", ""},
		{"volume create", event("volume", "create", "v"), "", "v"},
		{"volume mount", event("volume", "mount", "v"), "", "v"},
		{"volume unmount", event("volume", "unmount", "v"), "", "v"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usageLog := usage.New()
			shouldWake, err := apply(ctx, usageLog, newResolver(), tc.event)
			if err != nil || shouldWake {
				t.Fatalf("wake=%v err=%v", shouldWake, err)
			}
			view := usageLog.View()
			if tc.image != "" {
				if len(view.Images) != 1 || !view.Images[tc.image].Equal(t0) {
					t.Fatalf("images = %v", view.Images)
				}
			} else if len(view.Images) != 0 {
				t.Fatalf("images = %v", view.Images)
			}
			if tc.vol != "" {
				if len(view.Volumes) != 1 || !view.Volumes[tc.vol].Equal(t0) {
					t.Fatalf("volumes = %v", view.Volumes)
				}
			} else if len(view.Volumes) != 0 {
				t.Fatalf("volumes = %v", view.Volumes)
			}
		})
	}

	t.Run("image tag by ID skips resolution", func(t *testing.T) {
		usageLog := usage.New()
		resolver := newResolver()
		if _, err := apply(ctx, usageLog, resolver, event("image", "tag", "sha256:xyz")); err != nil {
			t.Fatal(err)
		}
		if !usageLog.View().Images["sha256:xyz"].Equal(t0) || resolver.imageIDCalled != 0 {
			t.Fatalf("images = %v, ImageID calls = %d", usageLog.View().Images, resolver.imageIDCalled)
		}
	})

	t.Run("deletes drop entries", func(t *testing.T) {
		usageLog := usage.New()
		usageLog.TouchImage("sha256:img", t0)
		usageLog.TouchVolume("v", t0)
		if _, err := apply(ctx, usageLog, newResolver(), event("image", "delete", "sha256:img")); err != nil {
			t.Fatal(err)
		}
		if _, err := apply(ctx, usageLog, newResolver(), event("volume", "destroy", "v")); err != nil {
			t.Fatal(err)
		}
		if view := usageLog.View(); len(view.Images) != 0 || len(view.Volumes) != 0 {
			t.Fatalf("view = %+v", view)
		}
	})

	for _, action := range []string{"die", "destroy"} {
		t.Run("container "+action+" wakes", func(t *testing.T) {
			usageLog := usage.New()
			shouldWake, err := apply(ctx, usageLog, newResolver(), event("container", action, "c1"))
			if err != nil || !shouldWake {
				t.Fatalf("wake=%v err=%v", shouldWake, err)
			}
			if view := usageLog.View(); len(view.Images) != 0 || len(view.Volumes) != 0 {
				t.Fatalf("view = %+v", view)
			}
		})
	}

	for _, event := range []docker.Event{
		event("image", "untag", "sha256:img"),
		event("container", "attach", "c1"),
		event("network", "connect", "n1"),
	} {
		t.Run(event.Type+" "+event.Action+" ignored", func(t *testing.T) {
			usageLog := usage.New()
			shouldWake, err := apply(ctx, usageLog, newResolver(), event)
			if err != nil || shouldWake {
				t.Fatalf("wake=%v err=%v", shouldWake, err)
			}
			if view := usageLog.View(); len(view.Images) != 0 || len(view.Volumes) != 0 {
				t.Fatalf("view = %+v", view)
			}
		})
	}
}

func TestApplyContainerGoneFallsBackToImageName(t *testing.T) {
	ctx := context.Background()
	event := event("container", "create", "c2")
	event.Image = "alpine:3.20"

	usageLog := usage.New()
	shouldWake, err := apply(ctx, usageLog, newResolver(), event)
	if err != nil || shouldWake {
		t.Fatalf("wake=%v err=%v", shouldWake, err)
	}
	if !usageLog.View().Images["sha256:alp"].Equal(t0) {
		t.Fatalf("images = %v", usageLog.View().Images)
	}

	usageLog = usage.New()
	event.Image = "missing:1"
	if _, err := apply(ctx, usageLog, newResolver(), event); err == nil {
		t.Fatal("expected an error")
	}
	if view := usageLog.View(); len(view.Images) != 0 {
		t.Fatalf("images = %v", view.Images)
	}
}

func TestApplyContainerInspectFailureFallsBackToImageName(t *testing.T) {
	event := event("container", "start", "c1")
	event.Image = "alpine:3.20"
	usageLog := usage.New()
	if _, err := apply(context.Background(), usageLog, timeoutResolver{newResolver()}, event); err != nil {
		t.Fatal(err)
	}
	if !usageLog.View().Images["sha256:alp"].Equal(t0) {
		t.Fatalf("images = %v", usageLog.View().Images)
	}

	event.Image = "missing:1"
	usageLog = usage.New()
	_, err := apply(context.Background(), usageLog, timeoutResolver{newResolver()}, event)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, notFound{}) {
		t.Fatalf("err = %v, want both failures", err)
	}
	if len(usageLog.View().Images) != 0 {
		t.Fatalf("images = %v", usageLog.View().Images)
	}
}

type timeoutResolver struct{ *fakeResolver }

func (timeoutResolver) ContainerImage(context.Context, string) (string, error) {
	return "", context.DeadlineExceeded
}

type scriptedStream struct {
	events     []docker.Event
	err        error
	isBlocking bool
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

func (source *fakeSource) Replay(_ context.Context, since, until time.Time) ([]docker.Event, error) {
	source.mu.Lock()
	defer source.mu.Unlock()
	n := len(source.windows)
	source.windows = append(source.windows, window{since, until})
	if n < len(source.replays) {
		return source.replays[n].events, source.replays[n].err
	}
	return nil, source.replayErr
}

func (source *fakeSource) replayed() []window {
	source.mu.Lock()
	defer source.mu.Unlock()
	return append([]window(nil), source.windows...)
}

func (source *fakeSource) Events(ctx context.Context, since time.Time, types ...string) iter.Seq2[docker.Event, error] {
	stream := strings.Join(types, ",")
	source.mu.Lock()
	n := len(source.since[stream])
	source.since[stream] = append(source.since[stream], since)
	var script scriptedStream
	if n < len(source.streams) {
		script = source.streams[n]
	} else {
		script = scriptedStream{isBlocking: true}
	}
	source.mu.Unlock()
	source.calls <- struct{}{}

	return func(yield func(docker.Event, error) bool) {
		for _, event := range script.events {
			if !slices.Contains(types, event.Type) {
				continue
			}
			if ctx.Err() != nil || !yield(event, nil) {
				return
			}
		}
		if script.isBlocking {
			<-ctx.Done()
			yield(docker.Event{}, ctx.Err())
			return
		}
		if script.err != nil {
			yield(docker.Event{}, script.err)
		}
	}
}

func (source *fakeSource) sinces(stream string) []time.Time {
	source.mu.Lock()
	defer source.mu.Unlock()
	return slices.Clone(source.since[stream])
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

func runAsync(ctx context.Context, source Source, usageLog *usage.Log, resolver Resolver, options Options) <-chan struct{} {
	return runAsyncLogging(ctx, source, usageLog, resolver, options, discard())
}

func runAsyncLogging(ctx context.Context, source Source, usageLog *usage.Log, resolver Resolver, options Options, logger *slog.Logger) <-chan struct{} {
	tracker := New(options, Deps{
		Source:   source,
		Resolver: resolver,
		Usage:    usageLog,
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
	source := newSource(
		scriptedStream{events: []docker.Event{{Type: "volume", Action: "create", ID: "a", Time: t1}}, err: errors.New("boom")},
		scriptedStream{events: []docker.Event{{Type: "volume", Action: "create", ID: "b", Time: t2}}, isBlocking: true},
	)
	usageLog := usage.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usageLog, newResolver(), options(s0, 10*time.Millisecond, func() {}))

	waitFor(t, func() bool { view := usageLog.View(); return len(view.Volumes) == 2 })
	view := usageLog.View()
	if !view.Volumes["a"].Equal(t1) || !view.Volumes["b"].Equal(t2) {
		t.Fatalf("volumes = %v", view.Volumes)
	}
	cancel()
	waitDone(t, done)
	got := source.sinces(volumeStream)
	if len(got) != 2 || !got[0].Equal(replayEnd) || !got[1].Equal(t1) {
		t.Fatalf("since values = %v", got)
	}
}

func TestRunReconnectsWhenStreamClosesWithoutError(t *testing.T) {
	t1 := t0.Add(time.Minute)
	source := newSource(
		scriptedStream{events: []docker.Event{{Type: "volume", Action: "create", ID: "a", Time: t1}}},
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usage.New(), newResolver(), options(t0, 5*time.Millisecond, func() {}))
	waitFor(t, func() bool { return len(source.sinces(volumeStream)) == 2 })
	cancel()
	waitDone(t, done)
	if got := source.sinces(volumeStream); !got[1].Equal(t1) {
		t.Fatalf("since values = %v", got)
	}
}

func TestRunKeepsStreamAfterApplyError(t *testing.T) {
	source := newSource(scriptedStream{events: []docker.Event{
		{Type: "container", Action: "create", ID: "gone", Image: "missing:1", Time: t0},
		{Type: "image", Action: "tag", ID: "sha256:img", Time: t0.Add(time.Second)},
	}, isBlocking: true})
	usageLog := usage.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usageLog, newResolver(), options(t0, time.Hour, func() {}))
	waitFor(t, func() bool { return len(usageLog.View().Images) == 1 })
	if n := len(source.sinces(containerStream)); n != 1 {
		t.Fatalf("Events called %d times", n)
	}
	cancel()
	waitDone(t, done)
}

func TestRunCallsWake(t *testing.T) {
	source := newSource(scriptedStream{events: []docker.Event{
		{Type: "container", Action: "die", ID: "c1", Time: t0},
		{Type: "volume", Action: "create", ID: "v", Time: t0},
	}, isBlocking: true})
	var mu sync.Mutex
	wakes := 0
	usageLog := usage.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usageLog, newResolver(), options(t0, time.Hour, func() { mu.Lock(); wakes++; mu.Unlock() }))
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return wakes > 0 && len(usageLog.View().Volumes) == 1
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
	source := newSource(scriptedStream{err: errors.New("boom")})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usage.New(), newResolver(), options(t0, time.Hour, func() {}))
	for range liveStreams {
		<-source.calls
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	waitDone(t, done)
	for _, stream := range []string{volumeStream, containerStream} {
		if n := len(source.sinces(stream)); n != 1 {
			t.Fatalf("Events called %d times for %s", n, stream)
		}
	}
}

func TestRunReturnsWhenCancelledWhileStreaming(t *testing.T) {
	source := newSource(scriptedStream{isBlocking: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usage.New(), newResolver(), options(t0, time.Hour, func() {}))
	<-source.calls
	cancel()
	waitDone(t, done)
}

type blockingResolver struct {
	*fakeResolver
	inspecting chan struct{}
	release    chan struct{}
}

func (resolver blockingResolver) ContainerImage(ctx context.Context, id string) (string, error) {
	resolver.inspecting <- struct{}{}
	select {
	case <-resolver.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return resolver.fakeResolver.ContainerImage(ctx, id)
}

func TestVolumeEventsDoNotWaitForAContainerInspect(t *testing.T) {
	mounted := t0.Add(time.Second)
	source := newSource(scriptedStream{events: []docker.Event{
		{Type: "container", Action: "start", ID: "c1", Time: t0},
		{Type: "volume", Action: "mount", ID: "work", Time: mounted},
	}, isBlocking: true})
	resolver := blockingResolver{newResolver(), make(chan struct{}, 1), make(chan struct{})}
	usageLog := usage.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usageLog, resolver, options(t0, time.Hour, func() {}))

	<-resolver.inspecting
	waitFor(t, func() bool { return usageLog.View().Volumes["work"].Equal(mounted) })
	if images := usageLog.View().Images; len(images) != 0 {
		t.Errorf("images = %v while the inspect is still blocked, want none", images)
	}
	close(resolver.release)
	waitFor(t, func() bool { return usageLog.View().Images["sha256:img"].Equal(t0) })
	cancel()
	waitDone(t, done)
}

type readiness struct {
	mu       sync.Mutex
	calls    int
	views    []usage.View
	usageLog *usage.Log
}

func (readiness *readiness) ready() {
	readiness.mu.Lock()
	defer readiness.mu.Unlock()
	readiness.calls++
	readiness.views = append(readiness.views, readiness.usageLog.View())
}

func (readiness *readiness) count() int {
	readiness.mu.Lock()
	defer readiness.mu.Unlock()
	return readiness.calls
}

func TestCatchUpAppliesReplayBeforeReady(t *testing.T) {
	podStart := t0.Add(-time.Hour)
	source := newSource()
	source.replays = []scriptedReplay{{events: []docker.Event{
		{Type: "network", Action: "create", ID: "n1", Time: podStart.Add(time.Minute)},
		{Type: "volume", Action: "mount", ID: "work", Time: podStart.Add(2 * time.Minute)},
		{Type: "container", Action: "create", ID: "c1", Time: podStart.Add(3 * time.Minute)},
	}}}
	usageLog := usage.New()
	signal := &readiness{usageLog: usageLog}
	options := options(podStart, time.Hour, func() {})
	options.Ready = signal.ready
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usageLog, newResolver(), options)

	for range liveStreams {
		<-source.calls
	}
	cancel()
	waitDone(t, done)
	if signal.count() != 1 {
		t.Fatalf("Ready called %d times, want 1", signal.count())
	}
	view := signal.views[0]
	if !view.Volumes["work"].Equal(podStart.Add(2*time.Minute)) || !view.Images["sha256:img"].Equal(podStart.Add(3*time.Minute)) {
		t.Errorf("log at Ready = %+v, want volume work and image sha256:img from the replay", view)
	}
	if got := source.replayed(); len(got) != 1 || !got[0].since.Equal(podStart) || !got[0].until.Equal(replayEnd) {
		t.Errorf("replays = %v, want one from the pod start %s to %s", got, podStart, replayEnd)
	}
	for _, stream := range []string{volumeStream, containerStream} {
		if got := source.sinces(stream); len(got) != 1 || !got[0].Equal(replayEnd) {
			t.Errorf("live %s stream since = %v, want the end of the replay %s", stream, got, replayEnd)
		}
	}
}

func TestCatchUpRetriesUntilReplaySucceeds(t *testing.T) {
	source := newSource()
	source.replays = []scriptedReplay{
		{err: errors.New("boom")},
		{err: context.DeadlineExceeded},
		{events: []docker.Event{{Type: "volume", Action: "create", ID: "v", Time: t0}}},
	}
	usageLog := usage.New()
	signal := &readiness{usageLog: usageLog}
	options := options(t0.Add(-time.Hour), time.Millisecond, func() {})
	options.Ready = signal.ready
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usageLog, newResolver(), options)

	<-source.calls
	if n := len(source.replayed()); n != 3 {
		t.Errorf("replays before the live stream = %d, want 3", n)
	}
	cancel()
	waitDone(t, done)
	if signal.count() != 1 || !signal.views[0].Volumes["v"].Equal(t0) {
		t.Errorf("Ready called %d times with views %+v, want once with volume v", signal.count(), signal.views)
	}
}

func TestFailingCatchUpDoesNotSignalReady(t *testing.T) {
	source := newSource()
	source.replayErr = errors.New("boom")
	signal := &readiness{usageLog: usage.New()}
	options := options(t0, time.Millisecond, func() {})
	options.Ready = signal.ready
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usage.New(), newResolver(), options)

	waitFor(t, func() bool { return len(source.replayed()) >= 5 })
	cancel()
	waitDone(t, done)
	if n := len(source.replayed()); n < 5 {
		t.Errorf("replays = %d, want at least 5", n)
	}
	if signal.count() != 0 {
		t.Errorf("Ready called %d times, want 0", signal.count())
	}
	if n := len(source.sinces(volumeStream)) + len(source.sinces(containerStream)); n != 0 {
		t.Errorf("live streams opened %d times, want 0", n)
	}
}

func TestReadyIsSignalledOnceAcrossReconnects(t *testing.T) {
	source := newSource(scriptedStream{err: errors.New("boom")}, scriptedStream{err: errors.New("boom")}, scriptedStream{isBlocking: true})
	signal := &readiness{usageLog: usage.New()}
	options := options(t0, time.Millisecond, func() {})
	options.Ready = signal.ready
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, source, usage.New(), newResolver(), options)

	waitFor(t, func() bool { return len(source.sinces(volumeStream)) == 3 })
	cancel()
	waitDone(t, done)
	if n := len(source.replayed()); n != 1 {
		t.Errorf("replays = %d, want 1: a reconnect does not replay again", n)
	}
	if signal.count() != 1 {
		t.Errorf("Ready called %d times, want 1", signal.count())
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
		name       string
		events     []docker.Event
		shouldWarn bool
	}{
		{"full replay with a gap", full(covered.Add(time.Second)), true},
		{"full replay without a gap", full(covered), false},
		{"short replay", full(covered.Add(time.Second))[1:], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			source := newSource()
			source.replays = []scriptedReplay{{events: tc.events}}
			options := options(t0.Add(-time.Hour), time.Hour, func() {})
			options.Covered = covered
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := runAsyncLogging(ctx, source, usage.New(), newResolver(), options, slog.New(slog.NewTextHandler(&buf, nil)))
			<-source.calls
			cancel()
			waitDone(t, done)

			got := strings.Count(buf.String(), "were not replayed")
			if want := map[bool]int{true: 1, false: 0}[tc.shouldWarn]; got != want {
				t.Fatalf("warnings = %d, want %d; log:\n%s", got, want, buf.String())
			}
			if tc.shouldWarn {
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
