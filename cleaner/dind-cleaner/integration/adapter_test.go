//go:build integration

package integration

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/codefresh-io/dind-cleaner/internal/docker"
	"github.com/codefresh-io/dind-cleaner/internal/inventory"
)

const adapterTimeout = 30 * time.Second

func TestAdapterAgainstDaemon(t *testing.T) {
	start := time.Now()
	p := NewEnv(t).StartPod(t, PodOptions{Env: cleanerOff})
	busybox := p.SeedBusybox()
	p.MustDocker("rmi", busyboxImage, busybox)
	p.MustDocker("pull", busybox)

	ad, err := docker.NewClient(adapterTimeout, client.WithHost(p.Host()))
	if err != nil {
		t.Fatalf("creating the adapter for %s: %v", p.Host(), err)
	}
	ctx := t.Context()

	p.ImportImage("imp:1", 1)
	p.ImportImage("two:1", 1)
	p.MustDocker("tag", "two:1", "two:2")
	p.MustDocker("volume", "create", "named1")
	p.MustDocker("volume", "create", "unused1")
	p.MustDocker("network", "create", "unused-net")
	p.MustDocker("run", "--name", "c1", "-v", "named1:/n", "-v", "/anon", busybox, "true")
	p.BuildKit("FROM "+busybox+"\nLABEL dind-cleaner.it=adapter\n", "-t", "lbl:1")
	p.BuildKit(blobDockerfile(busybox, 1, 5), "--output", "type=cacheonly")

	busyboxID, err := ad.ImageID(ctx, busybox)
	if err != nil {
		t.Fatalf("ImageID(%s): %v", busybox, err)
	}
	if !strings.HasPrefix(busyboxID, "sha256:") {
		t.Errorf("ImageID(%s) = %q, want a sha256: ID", busybox, busyboxID)
	}
	if viaID, err := ad.ImageID(ctx, busyboxID); err != nil || viaID != busyboxID {
		t.Errorf("ImageID(%s) = %q, %v, want the same ID", busyboxID, viaID, err)
	}

	c1ID := strings.TrimSpace(p.MustDocker("inspect", "-f", "{{.Id}}", "c1"))
	snap := snapshot(t, ctx, ad)

	imp := imageByTag(t, snap, "imp:1")
	if len(imp.Digests) != 0 {
		t.Errorf("imported image has digests %v, want none", imp.Digests)
	}
	if imp.Created.IsZero() {
		t.Error("imported image has a zero Created")
	}
	pulled := imageByTag(t, snap, busybox)
	if len(pulled.Digests) < 1 {
		t.Errorf("pulled image %s has no digests", busybox)
	}
	if pulled.ID != busyboxID {
		t.Errorf("pulled image ID = %q, want %q", pulled.ID, busyboxID)
	}

	named := volumeByName(t, snap, "named1")
	if named.Anonymous || named.Created.IsZero() {
		t.Errorf("named volume = %+v, want Anonymous false and a Created time", named)
	}
	anon := anonymousVolumes(snap)
	if len(anon) != 1 || anon[0].Created.IsZero() {
		t.Fatalf("anonymous volumes = %+v, want exactly one with a Created time", anon)
	}
	anon1 := anon[0].Name

	c1 := containerByID(t, snap, c1ID)
	if c1.State != "exited" || c1.ImageID != busyboxID || c1.Created.IsZero() {
		t.Errorf("container c1 = %+v, want state exited, image %s and a Created time", c1, busyboxID)
	}
	if len(c1.Volumes) != 2 || !contains(c1.Volumes, "named1") || !contains(c1.Volumes, anon1) {
		t.Errorf("container c1 volumes = %v, want [named1 %s]", c1.Volumes, anon1)
	}
	listed, err := ad.Containers(ctx)
	if err != nil {
		t.Fatalf("Containers: %v", err)
	}
	if lc := containerByID(t, inventory.Snapshot{Containers: listed}, c1ID); lc.State != c1.State || !slices.Equal(lc.Volumes, c1.Volumes) {
		t.Errorf("Containers lists c1 as %+v, want it as in the snapshot, %+v", lc, c1)
	}

	if len(snap.BuildCache) == 0 {
		t.Error("snapshot has no build cache records after a build")
	}
	usable := false
	for _, r := range snap.BuildCache {
		if !r.LastUsed.IsZero() && r.Size > 0 {
			usable = true
		}
	}
	if !usable {
		t.Errorf("no build cache record has a LastUsed time and a Size: %+v", snap.BuildCache)
	}

	gotImage, err := ad.ContainerImage(ctx, c1ID)
	if err != nil || gotImage != busyboxID {
		t.Errorf("ContainerImage(c1) = %q, %v, want %q", gotImage, err, busyboxID)
	}
	missing := strings.Repeat("0", 64)
	if _, err := ad.ContainerImage(ctx, missing); !docker.IsNotFound(err) {
		t.Errorf("ContainerImage of a missing container: error %v, want one satisfying IsNotFound", err)
	}

	labelledID, err := ad.ImageID(ctx, "lbl:1")
	if err != nil {
		t.Fatalf("ImageID(lbl:1): %v", err)
	}
	labelled, err := ad.ImagesByLabel(ctx, "dind-cleaner.it=adapter")
	if err != nil {
		t.Fatalf("ImagesByLabel: %v", err)
	}
	if len(labelled) != 1 || labelled[0].ID != labelledID {
		t.Errorf("ImagesByLabel = %+v, want only the image %s", labelled, labelledID)
	}

	if err := ad.RemoveVolume(ctx, "unused1"); err != nil {
		t.Errorf("RemoveVolume of an unused volume: %v", err)
	}
	if err := ad.RemoveVolume(ctx, "named1"); err == nil {
		t.Error("RemoveVolume of a volume mounted by a container succeeded, want an error")
	}
	snap = snapshot(t, ctx, ad)
	if hasVolume(snap, "unused1") {
		t.Error("unused1 is still listed after RemoveVolume")
	}
	if !hasVolume(snap, "named1") {
		t.Error("named1 disappeared although a container mounts it")
	}

	if err := ad.RemoveContainer(ctx, c1ID, docker.RemoveContainerOptions{}); err != nil {
		t.Fatalf("RemoveContainer(c1): %v", err)
	}
	snap = snapshot(t, ctx, ad)
	if hasContainer(snap, c1ID) {
		t.Error("c1 is still listed after RemoveContainer")
	}
	if !hasVolume(snap, anon1) {
		t.Errorf("RemoveContainer without RemoveVolumes removed the anonymous volume %s", anon1)
	}

	p.MustDocker("run", "--name", "c2", "-v", "/anon", busybox, "true")
	c2ID := strings.TrimSpace(p.MustDocker("inspect", "-f", "{{.Id}}", "c2"))
	c2 := containerByID(t, snapshot(t, ctx, ad), c2ID)
	if len(c2.Volumes) != 1 {
		t.Fatalf("container c2 volumes = %v, want exactly its anonymous volume", c2.Volumes)
	}
	anon2 := c2.Volumes[0]
	if err := ad.RemoveContainer(ctx, c2ID, docker.RemoveContainerOptions{RemoveVolumes: true}); err != nil {
		t.Fatalf("RemoveContainer(c2, RemoveVolumes): %v", err)
	}
	snap = snapshot(t, ctx, ad)
	if hasVolume(snap, anon2) {
		t.Errorf("RemoveContainer with RemoveVolumes left the anonymous volume %s", anon2)
	}

	twoID, err := ad.ImageID(ctx, "two:1")
	if err != nil {
		t.Fatalf("ImageID(two:1): %v", err)
	}
	if two := imageByTag(t, snap, "two:1"); !contains(two.Tags, "two:2") {
		t.Errorf("image %s has tags %v, want both two:1 and two:2", twoID, two.Tags)
	}
	if err := ad.RemoveImage(ctx, twoID); err != nil {
		t.Fatalf("RemoveImage(%s): %v", twoID, err)
	}
	for _, img := range snapshot(t, ctx, ad).Images {
		if img.ID == twoID {
			t.Errorf("image %s with tags %v is still listed after RemoveImage", twoID, img.Tags)
		}
	}

	deleted, err := ad.PruneBuildCache(ctx, docker.PruneOptions{Until: time.Now()})
	if err != nil {
		t.Fatalf("PruneBuildCache: %v", err)
	}
	if deleted <= 0 {
		t.Errorf("PruneBuildCache deleted %d records, want more than zero", deleted)
	}

	if err := ad.PruneNetworks(ctx); err != nil {
		t.Fatalf("PruneNetworks: %v", err)
	}
	if networks := p.MustDocker("network", "ls", "--format", "{{.Name}}"); strings.Contains(networks, "unused-net") {
		t.Errorf("unused-net is still listed after PruneNetworks:\n%s", networks)
	}

	evCtx, cancel := context.WithTimeout(ctx, eventWait)
	defer cancel()
	var created *docker.Event
	for ev, err := range ad.Events(evCtx, start, "container", "image") {
		if err != nil {
			t.Fatalf("event stream failed before a container create event for %s: %v", busybox, err)
		}
		if ev.Type == "container" && ev.Action == "create" && ev.Image == busybox {
			created = &ev
			break
		}
	}
	if created == nil {
		t.Fatalf("event stream ended before a container create event for %s", busybox)
	}
	if !created.Time.After(start) {
		t.Errorf("create event time %s is not after the subscription start %s", created.Time, start)
	}

	until := time.Now()
	replayStart := time.Now()
	replayed, err := ad.Replay(ctx, start, until)
	if err != nil {
		t.Fatalf("Replay(%s, %s): %v", start, until, err)
	}
	if took := time.Since(replayStart); took > 10*time.Second {
		t.Errorf("Replay took %s, want it to end with the stored events", took)
	}
	var replayedCreate, replayedNetwork bool
	for _, ev := range replayed {
		if ev.Time.Before(start) || ev.Time.After(until) {
			t.Errorf("replayed event %+v is outside %s..%s", ev, start, until)
		}
		replayedCreate = replayedCreate || ev.Type == "container" && ev.Action == "create" && ev.ID == created.ID
		replayedNetwork = replayedNetwork || ev.Type == "network"
	}
	if !replayedCreate {
		t.Errorf("Replay returned %d events without the container create event %s", len(replayed), created.ID)
	}
	if !replayedNetwork {
		t.Errorf("Replay returned %d events without a network event, want every event type", len(replayed))
	}
}

func snapshot(t *testing.T, ctx context.Context, ad *docker.Client) inventory.Snapshot {
	t.Helper()
	snap, err := ad.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return snap
}

func imageByTag(t *testing.T, snap inventory.Snapshot, tag string) inventory.Image {
	t.Helper()
	for _, img := range snap.Images {
		if contains(img.Tags, tag) {
			return img
		}
	}
	t.Fatalf("no image tagged %s in %+v", tag, snap.Images)
	return inventory.Image{}
}

func volumeByName(t *testing.T, snap inventory.Snapshot, name string) inventory.Volume {
	t.Helper()
	for _, v := range snap.Volumes {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("no volume %s in %+v", name, snap.Volumes)
	return inventory.Volume{}
}

func hasVolume(snap inventory.Snapshot, name string) bool {
	for _, v := range snap.Volumes {
		if v.Name == name {
			return true
		}
	}
	return false
}

func anonymousVolumes(snap inventory.Snapshot) []inventory.Volume {
	var out []inventory.Volume
	for _, v := range snap.Volumes {
		if v.Anonymous {
			out = append(out, v)
		}
	}
	return out
}

func containerByID(t *testing.T, snap inventory.Snapshot, id string) inventory.Container {
	t.Helper()
	for _, c := range snap.Containers {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no container %s in %+v", id, snap.Containers)
	return inventory.Container{}
}

func hasContainer(snap inventory.Snapshot, id string) bool {
	for _, c := range snap.Containers {
		if c.ID == id {
			return true
		}
	}
	return false
}
