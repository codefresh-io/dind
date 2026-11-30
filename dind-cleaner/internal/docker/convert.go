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

func toImage(from image.Summary) inventory.Image {
	return inventory.Image{
		ID:      from.ID,
		Tags:    withoutPlaceholders(from.RepoTags),
		Digests: withoutPlaceholders(from.RepoDigests),
		Created: time.Unix(from.Created, 0),
		Labels:  from.Labels,
	}
}

func withoutPlaceholders(refs []string) []string {
	var out []string
	for _, ref := range refs {
		if !strings.Contains(ref, "<none>") {
			out = append(out, ref)
		}
	}
	return out
}

func toVolume(from volume.Volume) inventory.Volume {
	_, isAnonymous := from.Labels[anonymousVolumeLabel]
	created, err := time.Parse(time.RFC3339Nano, from.CreatedAt)
	if err != nil {
		created = time.Time{}
	}
	return inventory.Volume{Name: from.Name, Created: created, IsAnonymous: isAnonymous}
}

func toContainer(from container.Summary) inventory.Container {
	var volumes []string
	for _, mountPoint := range from.Mounts {
		if mountPoint.Type == mount.TypeVolume {
			volumes = append(volumes, mountPoint.Name)
		}
	}
	return inventory.Container{
		ID:      from.ID,
		ImageID: from.ImageID,
		State:   string(from.State),
		Created: time.Unix(from.Created, 0),
		Volumes: volumes,
	}
}

func toCacheRecord(from build.CacheRecord) inventory.CacheRecord {
	lastUsed := from.CreatedAt
	if from.LastUsedAt != nil {
		lastUsed = *from.LastUsedAt
	}
	return inventory.CacheRecord{
		ID:       from.ID,
		Type:     from.Type,
		Size:     from.Size,
		Created:  from.CreatedAt,
		LastUsed: lastUsed,
		IsInUse:  from.InUse,
		IsShared: from.Shared,
	}
}

func toEvent(from events.Message) Event {
	return Event{
		Type:   string(from.Type),
		Action: string(from.Action),
		ID:     from.Actor.ID,
		Image:  from.Actor.Attributes["image"],
		Time:   time.Unix(0, from.TimeNano),
	}
}

func stamp(at time.Time) string {
	return fmt.Sprintf("%d.%09d", at.Unix(), at.Nanosecond())
}
