package tracker

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/docker"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

type Resolver interface {
	ContainerImage(ctx context.Context, containerID string) (string, error)
	ImageID(ctx context.Context, ref string) (string, error)
}

type Source interface {
	// Events yields the live events of the given types. When the stream
	// breaks it yields the error and ends.
	Events(ctx context.Context, since time.Time, types ...string) iter.Seq2[docker.Event, error]
	Replay(ctx context.Context, since, until time.Time) ([]docker.Event, error)
}

// liveStreams are the event types of each live stream. A volume event needs
// no Docker call to apply, while a container event waits for an inspect. On
// its own stream a volume's use is recorded at once, so a pass cannot take a
// volume the running build has just mounted for cache from before the build.
var liveStreams = [][]string{{docker.EventVolume}, {docker.EventContainer, docker.EventImage}}

// dockerEventBuffer is how many events of all types Docker keeps for replay.
const dockerEventBuffer = 256

type Options struct {
	PodStart time.Time
	// Covered is the time up to which the usage log already holds every use:
	// the last write of a state file this pod wrote, otherwise PodStart.
	Covered       time.Time
	RetryInterval time.Duration
	// Ready is called once, after the catch-up.
	Ready func()
	// Wake is called when an event may have created eviction candidates.
	Wake func()
}

type Deps struct {
	Source   Source
	Resolver Resolver
	Usage    *usage.Log
	Logger   *slog.Logger
	Now      func() time.Time
}

type Tracker struct {
	podStart      time.Time
	covered       time.Time
	retryInterval time.Duration
	ready         func()
	wake          func()

	source   Source
	resolver Resolver
	usage    *usage.Log
	logger   *slog.Logger
	now      func() time.Time
}

func New(options Options, deps Deps) *Tracker {
	return &Tracker{
		podStart:      options.PodStart,
		covered:       options.Covered,
		retryInterval: options.RetryInterval,
		ready:         options.Ready,
		wake:          options.Wake,
		source:        deps.Source,
		resolver:      deps.Resolver,
		usage:         deps.Usage,
		logger:        deps.Logger,
		now:           deps.Now,
	}
}

// Run replays every event since the pod start before it calls Ready, retrying
// until a replay completes, so that no removal decides on a log that misses a
// use made in this pod. It then follows the live streams from the end of the
// replay, reconnecting after errors, until ctx is done.
func (tracker *Tracker) Run(ctx context.Context) {
	since, ok := tracker.catchUp(ctx)
	if !ok {
		return
	}
	tracker.ready()
	var streams sync.WaitGroup
	for _, types := range liveStreams {
		streams.Go(func() { tracker.follow(ctx, since, types) })
	}
	streams.Wait()
}

func (tracker *Tracker) catchUp(ctx context.Context) (time.Time, bool) {
	for {
		until := tracker.now()
		events, err := tracker.source.Replay(ctx, tracker.podStart, until)
		if err == nil {
			for _, event := range events {
				tracker.record(ctx, event, tracker.logger)
			}
			tracker.warnIfWindowLost(events)
			return until, true
		}
		if ctx.Err() != nil {
			return time.Time{}, false
		}
		tracker.logger.Warn("cannot replay the events since the pod start; retrying", "error", err)
		if !wait(ctx, tracker.retryInterval) {
			return time.Time{}, false
		}
	}
}

// warnIfWindowLost warns when a replay filled Docker's buffer and starts after
// the time the log covers: the events in between are gone.
func (tracker *Tracker) warnIfWindowLost(events []docker.Event) {
	if len(events) < dockerEventBuffer {
		return
	}
	oldest := events[0].Time
	for _, event := range events[1:] {
		if event.Time.Before(oldest) {
			oldest = event.Time
		}
	}
	if !oldest.After(tracker.covered) {
		return
	}
	tracker.logger.Warn("events between covered and oldest_replayed were not replayed; items used only then may be treated as cache from before this build",
		"covered", tracker.covered.UTC().Format(time.RFC3339Nano),
		"oldest_replayed", oldest.UTC().Format(time.RFC3339Nano))
}

func (tracker *Tracker) follow(ctx context.Context, since time.Time, types []string) {
	logger := tracker.logger.With("events", strings.Join(types, ","))
	for ctx.Err() == nil {
		since = tracker.consume(ctx, since, types, logger)
		if !wait(ctx, tracker.retryInterval) {
			return
		}
	}
}

// consume applies one live stream until it breaks and returns the time of
// the last event it applied, from which the next connection continues.
func (tracker *Tracker) consume(ctx context.Context, since time.Time, types []string, logger *slog.Logger) time.Time {
	for event, err := range tracker.source.Events(ctx, since, types...) {
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("event stream failed", "error", err)
			}
			return since
		}
		shouldWake := tracker.record(ctx, event, logger)
		if event.Time.After(since) {
			since = event.Time
		}
		if shouldWake && tracker.wake != nil {
			tracker.wake()
		}
	}
	if ctx.Err() == nil {
		logger.Warn("event stream ended")
	}
	return since
}

func (tracker *Tracker) record(ctx context.Context, event docker.Event, logger *slog.Logger) (shouldWake bool) {
	shouldWake, err := tracker.apply(ctx, event)
	if err != nil {
		logger.Warn("event not recorded", "type", event.Type, "action", event.Action, "id", event.ID, "error", err)
	}
	return shouldWake
}

// apply records one event in the usage log. shouldWake is true when the
// event may have created eviction candidates: a container died or was removed.
func (tracker *Tracker) apply(ctx context.Context, event docker.Event) (shouldWake bool, err error) {
	switch event.Type {
	case docker.EventContainer:
		switch event.Action {
		case docker.ActionCreate, docker.ActionStart:
			id, err := tracker.containerImageID(ctx, event)
			if err != nil {
				return false, err
			}
			tracker.usage.TouchImage(id, event.Time)
		case docker.ActionDie, docker.ActionDestroy:
			return true, nil
		}
	case docker.EventImage:
		switch event.Action {
		case docker.ActionPull, docker.ActionTag, docker.ActionLoad, docker.ActionImport, docker.ActionPush, docker.ActionSave:
			id, err := tracker.imageID(ctx, event.ID)
			if err != nil {
				return false, err
			}
			tracker.usage.TouchImage(id, event.Time)
		case docker.ActionDelete:
			tracker.usage.DropImage(event.ID)
		}
	case docker.EventVolume:
		switch event.Action {
		case docker.ActionCreate, docker.ActionMount, docker.ActionUnmount:
			tracker.usage.TouchVolume(event.ID, event.Time)
		case docker.ActionDestroy:
			tracker.usage.DropVolume(event.ID)
		}
	}
	return false, nil
}

// A missed use lets a hot image be evicted, while a wrong touch only protects an image
// a little longer, so any inspect failure (a container already gone, a timeout) falls
// back to the image name the container was created from.
func (tracker *Tracker) containerImageID(ctx context.Context, event docker.Event) (string, error) {
	id, err := tracker.resolver.ContainerImage(ctx, event.ID)
	if err == nil {
		return id, nil
	}
	if event.Image == "" {
		return "", fmt.Errorf("resolve image of container %s: %w", event.ID, err)
	}
	id, nameErr := tracker.imageID(ctx, event.Image)
	if nameErr != nil {
		return "", fmt.Errorf("container %s: %w", event.ID, errors.Join(err, nameErr))
	}
	return id, nil
}

func (tracker *Tracker) imageID(ctx context.Context, ref string) (string, error) {
	if strings.HasPrefix(ref, "sha256:") {
		return ref, nil
	}
	id, err := tracker.resolver.ImageID(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("resolve image %s: %w", ref, err)
	}
	return id, nil
}

func wait(ctx context.Context, delay time.Duration) (hasElapsed bool) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
