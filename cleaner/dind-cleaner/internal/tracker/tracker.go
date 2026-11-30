package tracker

import (
	"context"
	"errors"
	"fmt"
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
	Events(ctx context.Context, since time.Time, types ...string) (<-chan docker.Event, <-chan error)
	Replay(ctx context.Context, since, until time.Time) ([]docker.Event, error)
}

// liveStreams are the event types of each live stream. A volume event needs
// no Docker call to apply, while a container event waits for an inspect. On
// its own stream a volume's use is recorded at once, so a pass cannot take a
// volume the running build has just mounted for cache from before the build.
var liveStreams = [][]string{{"volume"}, {"container", "image"}}

// dockerEventBuffer is how many events of all types Docker keeps for replay.
const dockerEventBuffer = 256

type Options struct {
	PodStart time.Time
	// Covered is the time up to which the usage log already holds every use:
	// the last write of a state file this pod wrote, otherwise PodStart.
	Covered time.Time
	Retry   time.Duration
	Now     func() time.Time
	// Ready is called once, after the catch-up.
	Ready  func()
	Wake   func()
	Logger *slog.Logger
}

// Apply records one event in the log. wake is true when the event may have created
// eviction candidates: container "die" or "destroy".
func Apply(ctx context.Context, l *usage.Log, r Resolver, ev docker.Event) (wake bool, err error) {
	switch ev.Type {
	case "container":
		switch ev.Action {
		case "create", "start":
			id, err := containerImageID(ctx, r, ev)
			if err != nil {
				return false, err
			}
			l.TouchImage(id, ev.Time)
		case "die", "destroy":
			return true, nil
		}
	case "image":
		switch ev.Action {
		case "pull", "tag", "load", "import", "push", "save":
			id, err := imageID(ctx, r, ev.ID)
			if err != nil {
				return false, err
			}
			l.TouchImage(id, ev.Time)
		case "delete":
			l.DropImage(ev.ID)
		}
	case "volume":
		switch ev.Action {
		case "create", "mount", "unmount":
			l.TouchVolume(ev.ID, ev.Time)
		case "destroy":
			l.DropVolume(ev.ID)
		}
	}
	return false, nil
}

// A missed use lets a hot image be evicted, while a wrong touch only protects an image
// a little longer, so any inspect failure (a container already gone, a timeout) falls
// back to the image name the container was created from.
func containerImageID(ctx context.Context, r Resolver, ev docker.Event) (string, error) {
	id, err := r.ContainerImage(ctx, ev.ID)
	if err == nil {
		return id, nil
	}
	if ev.Image == "" {
		return "", fmt.Errorf("resolve image of container %s: %w", ev.ID, err)
	}
	id, nameErr := imageID(ctx, r, ev.Image)
	if nameErr != nil {
		return "", fmt.Errorf("container %s: %w", ev.ID, errors.Join(err, nameErr))
	}
	return id, nil
}

func imageID(ctx context.Context, r Resolver, ref string) (string, error) {
	if strings.HasPrefix(ref, "sha256:") {
		return ref, nil
	}
	id, err := r.ImageID(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("resolve image %s: %w", ref, err)
	}
	return id, nil
}

// Run replays every event since the pod start before it calls Ready, retrying
// until a replay completes, so that no removal decides on a log that misses a
// use made in this pod. It then follows the live streams from the end of the
// replay, reconnecting after errors, until ctx is done.
func Run(ctx context.Context, src Source, l *usage.Log, r Resolver, o Options) {
	since, ok := catchUp(ctx, src, l, r, o)
	if !ok {
		return
	}
	o.Ready()
	var streams sync.WaitGroup
	for _, types := range liveStreams {
		streams.Go(func() { follow(ctx, src, l, r, o, since, types) })
	}
	streams.Wait()
}

func follow(ctx context.Context, src Source, l *usage.Log, r Resolver, o Options, since time.Time, types []string) {
	logger := o.Logger.With("events", strings.Join(types, ","))
	for ctx.Err() == nil {
		since = consume(ctx, src, l, r, o.Wake, since, logger, types)
		if !wait(ctx, o.Retry) {
			return
		}
	}
}

func catchUp(ctx context.Context, src Source, l *usage.Log, r Resolver, o Options) (time.Time, bool) {
	for {
		until := o.Now()
		events, err := src.Replay(ctx, o.PodStart, until)
		if err == nil {
			for _, ev := range events {
				record(ctx, l, r, ev, o.Logger)
			}
			warnIfWindowLost(events, o)
			return until, true
		}
		if ctx.Err() != nil {
			return time.Time{}, false
		}
		o.Logger.Warn("cannot replay the events since the pod start; retrying", "error", err)
		if !wait(ctx, o.Retry) {
			return time.Time{}, false
		}
	}
}

// warnIfWindowLost warns when a replay filled Docker's buffer and starts after
// the time the log covers: the events in between are gone.
func warnIfWindowLost(events []docker.Event, o Options) {
	if len(events) < dockerEventBuffer {
		return
	}
	oldest := events[0].Time
	for _, ev := range events[1:] {
		if ev.Time.Before(oldest) {
			oldest = ev.Time
		}
	}
	if !oldest.After(o.Covered) {
		return
	}
	o.Logger.Warn("events between covered and oldest_replayed were not replayed; items used only then may be treated as cache from before this build",
		"covered", o.Covered.UTC().Format(time.RFC3339Nano),
		"oldest_replayed", oldest.UTC().Format(time.RFC3339Nano))
}

func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func record(ctx context.Context, l *usage.Log, r Resolver, ev docker.Event, logger *slog.Logger) bool {
	wake, err := Apply(ctx, l, r, ev)
	if err != nil {
		logger.Warn("event not recorded", "type", ev.Type, "action", ev.Action, "id", ev.ID, "error", err)
	}
	return wake
}

func consume(ctx context.Context, src Source, l *usage.Log, r Resolver, wake func(), since time.Time, logger *slog.Logger, types []string) time.Time {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events, errs := src.Events(streamCtx, since, types...)
	for {
		select {
		case <-ctx.Done():
			return since
		case err, ok := <-errs:
			if ok && err != nil {
				logger.Warn("event stream failed", "error", err)
			} else {
				logger.Warn("event stream ended")
			}
			return since
		case ev, ok := <-events:
			if !ok {
				select {
				case err := <-errs:
					if err != nil {
						logger.Warn("event stream failed", "error", err)
						return since
					}
				default:
				}
				logger.Warn("event stream ended")
				return since
			}
			w := record(ctx, l, r, ev, logger)
			if ev.Time.After(since) {
				since = ev.Time
			}
			if w && wake != nil {
				wake()
			}
		}
	}
}
