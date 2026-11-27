package docker

import (
	"fmt"
	"strings"
	"time"

	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"

	"github.com/codefresh-io/dind-cleaner/internal/inventory"
)

const anonymousVolumeLabel = "com.docker.volume.anonymous"

func toImage(s image.Summary) inventory.Image {
	return inventory.Image{
		ID:      s.ID,
		Tags:    withoutPlaceholders(s.RepoTags),
		Digests: withoutPlaceholders(s.RepoDigests),
		Created: time.Unix(s.Created, 0),
		Labels:  s.Labels,
	}
}

func withoutPlaceholders(refs []string) []string {
	var out []string
	for _, r := range refs {
		if !strings.Contains(r, "<none>") {
			out = append(out, r)
		}
	}
	return out
}

func toVolume(v volume.Volume) inventory.Volume {
	_, anonymous := v.Labels[anonymousVolumeLabel]
	created, err := time.Parse(time.RFC3339Nano, v.CreatedAt)
	if err != nil {
		created = time.Time{}
	}
	return inventory.Volume{Name: v.Name, Created: created, Anonymous: anonymous}
}

func toContainer(s container.Summary) inventory.Container {
	var volumes []string
	for _, m := range s.Mounts {
		if m.Type == mount.TypeVolume {
			volumes = append(volumes, m.Name)
		}
	}
	return inventory.Container{
		ID:      s.ID,
		ImageID: s.ImageID,
		State:   string(s.State),
		Created: time.Unix(s.Created, 0),
		Volumes: volumes,
	}
}

func toCacheRecord(r build.CacheRecord) inventory.CacheRecord {
	lastUsed := r.CreatedAt
	if r.LastUsedAt != nil {
		lastUsed = *r.LastUsedAt
	}
	return inventory.CacheRecord{
		ID:       r.ID,
		Type:     r.Type,
		Size:     r.Size,
		Created:  r.CreatedAt,
		LastUsed: lastUsed,
		InUse:    r.InUse,
		Shared:   r.Shared,
	}
}

func toEvent(m events.Message) Event {
	return Event{
		Type:   string(m.Type),
		Action: string(m.Action),
		ID:     m.Actor.ID,
		Image:  m.Actor.Attributes["image"],
		Time:   time.Unix(0, m.TimeNano),
	}
}

func stamp(t time.Time) string {
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}
