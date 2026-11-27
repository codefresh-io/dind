package tracker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/docker"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

type Resolver interface {
	ContainerImage(ctx context.Context, containerID string) (string, error)
	ImageID(ctx context.Context, ref string) (string, error)
}

type Source interface {
	Events(ctx context.Context, since time.Time) (<-chan docker.Event, <-chan error)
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

// Run consumes events until ctx is done, reconnecting after errors.
func Run(ctx context.Context, src Source, l *usage.Log, r Resolver, wake func(), since time.Time, retry time.Duration, logger *slog.Logger) {
	for ctx.Err() == nil {
		since = consume(ctx, src, l, r, wake, since, logger)
		if ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func consume(ctx context.Context, src Source, l *usage.Log, r Resolver, wake func(), since time.Time, logger *slog.Logger) time.Time {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events, errs := src.Events(streamCtx, since)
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
			w, err := Apply(ctx, l, r, ev)
			if err != nil {
				logger.Warn("event not recorded", "type", ev.Type, "action", ev.Action, "id", ev.ID, "error", err)
			}
			if ev.Time.After(since) {
				since = ev.Time
			}
			if w && wake != nil {
				wake()
			}
		}
	}
}
