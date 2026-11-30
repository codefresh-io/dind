package docker

import (
	"testing"
	"time"

	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"
)

func TestConvert(t *testing.T) {
	converted := toImage(image.Summary{ID: "sha256:a", RepoTags: []string{"<none>:<none>", "a:1"},
		RepoDigests: []string{"<none>@<none>"}, Created: 1700000000})
	if len(converted.Tags) != 1 || converted.Tags[0] != "a:1" {
		t.Errorf("Tags = %v, want [a:1]", converted.Tags)
	}
	if len(converted.Digests) != 0 {
		t.Errorf("Digests = %v, want none", converted.Digests)
	}
	if !converted.Created.Equal(time.Unix(1700000000, 0)) {
		t.Errorf("Created = %v, want %v", converted.Created, time.Unix(1700000000, 0))
	}
	if converted.ID != "sha256:a" {
		t.Errorf("ID = %q, want sha256:a", converted.ID)
	}

	digested := toImage(image.Summary{ID: "sha256:b", RepoDigests: []string{"r/a@sha256:ff"}})
	if len(digested.Digests) != 1 || digested.Digests[0] != "r/a@sha256:ff" {
		t.Errorf("Digests = %v, want [r/a@sha256:ff]", digested.Digests)
	}

	vol := toVolume(volume.Volume{Name: "v", CreatedAt: "2026-11-27T10:00:00Z",
		Labels: map[string]string{"com.docker.volume.anonymous": ""}})
	if !vol.IsAnonymous {
		t.Error("volume with the anonymous label: Anonymous = false")
	}
	if want := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC); !vol.Created.Equal(want) {
		t.Errorf("volume Created = %v, want %v", vol.Created, want)
	}
	if named := toVolume(volume.Volume{Name: "n"}); named.IsAnonymous {
		t.Error("volume without the label: Anonymous = true")
	}
	if bad := toVolume(volume.Volume{Name: "v", CreatedAt: "garbage"}); !bad.Created.IsZero() {
		t.Errorf("volume with an unparsable CreatedAt: Created = %v, want zero", bad.Created)
	}

	ctr := toContainer(container.Summary{ID: "c", ImageID: "sha256:a", State: container.StateExited, Created: 1700000000,
		Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: "v"}, {Type: mount.TypeBind, Source: "/x"}}})
	if ctr.State != "exited" {
		t.Errorf("container State = %q, want exited", ctr.State)
	}
	if len(ctr.Volumes) != 1 || ctr.Volumes[0] != "v" {
		t.Errorf("container Volumes = %v, want [v]", ctr.Volumes)
	}
	if ctr.ID != "c" || ctr.ImageID != "sha256:a" || !ctr.Created.Equal(time.Unix(1700000000, 0)) {
		t.Errorf("container = %+v", ctr)
	}

	created := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	record := toCacheRecord(build.CacheRecord{ID: "r", Type: "regular", Size: 5, CreatedAt: created, LastUsedAt: nil})
	if !record.LastUsed.Equal(created) {
		t.Errorf("cache record without LastUsedAt: LastUsed = %v, want %v", record.LastUsed, created)
	}
	if record.ID != "r" || record.Type != "regular" || record.Size != 5 || !record.Created.Equal(created) {
		t.Errorf("cache record = %+v", record)
	}
	used := created.Add(time.Hour)
	record = toCacheRecord(build.CacheRecord{ID: "r", CreatedAt: created, LastUsedAt: &used, InUse: true, Shared: true})
	if !record.LastUsed.Equal(used) {
		t.Errorf("cache record with LastUsedAt: LastUsed = %v, want %v", record.LastUsed, used)
	}
	if !record.IsInUse || !record.IsShared {
		t.Errorf("cache record flags = InUse %t, Shared %t, want both true", record.IsInUse, record.IsShared)
	}

	event := toEvent(events.Message{Type: events.ContainerEventType, Action: events.ActionCreate,
		Actor:    events.Actor{ID: "c1", Attributes: map[string]string{"image": "alpine:3.20"}},
		TimeNano: 1700000000123456789})
	if event.Type != "container" || event.Action != "create" || event.ID != "c1" || event.Image != "alpine:3.20" ||
		!event.Time.Equal(time.Unix(0, 1700000000123456789)) {
		t.Errorf("event = %+v", event)
	}

	if got, want := stamp(time.Unix(1700000000, 5)), "1700000000.000000005"; got != want {
		t.Errorf("stamp = %q, want %q", got, want)
	}
}
