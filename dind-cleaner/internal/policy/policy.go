package policy

import (
	"slices"
	"strings"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/inventory"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

type Kind string

const (
	Image      Kind = "image"
	Volume     Kind = "volume"
	BuildCache Kind = "build-cache"
	Container  Kind = "container"
)

type Input struct {
	Snapshot    inventory.Snapshot
	Usage       usage.View
	PodStart    time.Time
	KeepImages  config.Patterns
	KeepVolumes config.Patterns
}

// Candidate is one removal, with everything the removal needs.
type Candidate struct {
	Kind     Kind
	ID       string    // image ID, volume name or container ID; empty for build cache
	Tags     []string  // images only
	LastUsed time.Time // build cache: the oldest record in the batch; containers: creation time

	// Containers only.
	Volumes  []string // the volumes it mounts
	IsForced bool     // remove it even if it is running

	// Build cache only: one prune of a batch of records.
	Until          time.Time // prune records last used before this
	IncludesShared bool      // include shared and internal records
	MaxUsedBytes   int64     // stop once this much unshared cache is left; 0 prunes the whole batch
}

// Key identifies a candidate within a pass. A build-cache batch is the same
// batch whatever its bound.
type Key struct {
	Kind           Kind
	ID             string
	IncludesShared bool
	UntilUnixNano  int64
}

func (candidate Candidate) Key() Key {
	key := Key{Kind: candidate.Kind, ID: candidate.ID}
	if candidate.Kind == BuildCache {
		key.IncludesShared = candidate.IncludesShared
		key.UntilUnixNano = candidate.Until.UnixNano()
	}
	return key
}

type Counts struct {
	ImagesInUse     int
	VolumesInUse    int
	BuildCacheInUse int
	Containers      int
	Pinned          int
	ThisBuild       int
}

type item struct {
	candidate Candidate
	created   time.Time
	id        string
}

func compareItems(a, b item) int {
	if order := a.candidate.LastUsed.Compare(b.candidate.LastUsed); order != 0 {
		return order
	}
	if order := a.created.Compare(b.created); order != 0 {
		return order
	}
	return strings.Compare(a.id, b.id)
}

func sorted(items []item) []item {
	slices.SortFunc(items, compareItems)
	return items
}

func imageItem(image inventory.Image, used time.Time) item {
	return item{candidate: Candidate{Kind: Image, ID: image.ID, Tags: image.Tags, LastUsed: used}, created: image.Created, id: image.ID}
}

func volumeItem(volume inventory.Volume, used time.Time) item {
	return item{candidate: Candidate{Kind: Volume, ID: volume.Name, LastUsed: used}, created: volume.Created, id: volume.Name}
}

func recordItem(record inventory.CacheRecord) item {
	return item{candidate: Candidate{Kind: BuildCache, LastUsed: record.LastUsed}, created: record.Created, id: record.ID}
}

func containerItem(container inventory.Container) item {
	return item{candidate: Candidate{Kind: Container, ID: container.ID, LastUsed: container.Created, Volumes: container.Volumes}, created: container.Created, id: container.ID}
}

type inputState struct {
	input        Input
	imagesInUse  map[string]bool
	volumesInUse map[string]bool
}

func newInputState(input Input) inputState {
	state := inputState{input: input, imagesInUse: map[string]bool{}, volumesInUse: map[string]bool{}}
	for _, container := range input.Snapshot.Containers {
		state.imagesInUse[container.ImageID] = true
		for _, volume := range container.Volumes {
			state.volumesInUse[volume] = true
		}
	}
	return state
}

// usedAt returns the usage time and whether it is before this build. An item
// with no entry counts as this build and is dated thisBuild.
func (state inputState) usedAt(times map[string]time.Time, key string, thisBuild time.Time) (used time.Time, isBeforeThisBuild bool) {
	used, ok := times[key]
	if !ok {
		return thisBuild, false
	}
	return used, used.Before(state.input.PodStart)
}

func (state inputState) isImagePinned(image inventory.Image) bool {
	return state.input.KeepImages.Match(slices.Concat(image.Tags, image.Digests)...)
}

func (state inputState) isVolumePinned(volume inventory.Volume) bool {
	return state.input.KeepVolumes.Match(volume.Name)
}

func isTier1Record(record inventory.CacheRecord, podStart time.Time) bool {
	return record.LastUsed.Before(podStart) && !record.IsInUse && !record.IsShared && record.Type != inventory.CacheInternal && record.Type != inventory.CacheFrontend
}

// tier1Items returns the tier-1-eligible unreferenced anonymous volumes and,
// separately, the other tier-1-eligible items, both unsorted.
func (state inputState) tier1Items() (anonymous, rest []item) {
	for _, image := range state.input.Snapshot.Images {
		used, isBeforeThisBuild := state.usedAt(state.input.Usage.Images, image.ID, time.Time{})
		if isBeforeThisBuild && !state.imagesInUse[image.ID] && !state.isImagePinned(image) {
			rest = append(rest, imageItem(image, used))
		}
	}
	for _, volume := range state.input.Snapshot.Volumes {
		used, isBeforeThisBuild := state.usedAt(state.input.Usage.Volumes, volume.Name, time.Time{})
		if !isBeforeThisBuild || state.volumesInUse[volume.Name] || state.isVolumePinned(volume) {
			continue
		}
		if volume.IsAnonymous {
			anonymous = append(anonymous, volumeItem(volume, used))
		} else {
			rest = append(rest, volumeItem(volume, used))
		}
	}
	for _, record := range state.input.Snapshot.BuildCache {
		if isTier1Record(record, state.input.PodStart) {
			rest = append(rest, recordItem(record))
		}
	}
	return anonymous, rest
}

func candidates(items []item) []Candidate {
	out := make([]Candidate, 0, len(items))
	for _, queued := range items {
		out = append(out, queued.candidate)
	}
	return out
}

// collapse turns each run of consecutive cache records in a sorted queue into
// one build-cache candidate that prunes up to the next image or volume, or up
// to end when none follows. batch holds what all these candidates share.
func collapse(items []item, end time.Time, batch Candidate) []Candidate {
	out := make([]Candidate, 0, len(items))
	open := -1
	for _, queued := range items {
		if queued.candidate.Kind == BuildCache {
			if open < 0 {
				batch.LastUsed = queued.candidate.LastUsed
				out = append(out, batch)
				open = len(out) - 1
			}
			continue
		}
		if open >= 0 {
			out[open].Until = queued.candidate.LastUsed
			open = -1
		}
		out = append(out, queued.candidate)
	}
	if open >= 0 {
		out[open].Until = end
	}
	return out
}

// Leftovers returns the containers created before this pod started, in the
// order Docker lists them. They are what an unclean shutdown left behind and
// may still run, so their removal is forced.
func Leftovers(input Input) []Candidate {
	var out []Candidate
	for _, container := range input.Snapshot.Containers {
		if container.Created.Before(input.PodStart) {
			leftover := containerItem(container).candidate
			leftover.IsForced = true
			out = append(out, leftover)
		}
	}
	return out
}

// Tier1 returns the normal eviction queue. A build-cache prune in it is
// bounded to free pruneBytes; 0 leaves it unbounded.
func Tier1(input Input, pruneBytes int64) []Candidate {
	anonymous, rest := newInputState(input).tier1Items()
	batch := Candidate{Kind: BuildCache, MaxUsedBytes: pruneBound(input.Snapshot.BuildCache, pruneBytes)}
	return append(candidates(sorted(anonymous)), collapse(sorted(rest), input.PodStart, batch)...)
}

// Tier2 returns the emergency queue, least harmful first: this build's idle
// cache that can be recreated, then exited containers, then its images that
// exist only here. Its build-cache prunes are bounded like Tier1's.
func Tier2(input Input, now time.Time, pruneBytes int64) []Candidate {
	state := newInputState(input)
	var recreatable, exited, local []item
	for _, image := range input.Snapshot.Images {
		used, isBeforeThisBuild := state.usedAt(input.Usage.Images, image.ID, now)
		if isBeforeThisBuild || state.imagesInUse[image.ID] || state.isImagePinned(image) {
			continue
		}
		if len(image.Digests) > 0 {
			recreatable = append(recreatable, imageItem(image, used))
		} else {
			local = append(local, imageItem(image, used))
		}
	}
	for _, volume := range input.Snapshot.Volumes {
		used, isBeforeThisBuild := state.usedAt(input.Usage.Volumes, volume.Name, now)
		if volume.IsAnonymous && !isBeforeThisBuild && !state.volumesInUse[volume.Name] && !state.isVolumePinned(volume) {
			recreatable = append(recreatable, volumeItem(volume, used))
		}
	}
	for _, record := range input.Snapshot.BuildCache {
		if !record.IsInUse {
			recreatable = append(recreatable, recordItem(record))
		}
	}
	for _, container := range input.Snapshot.Containers {
		if container.State == inventory.ContainerExited {
			exited = append(exited, containerItem(container))
		}
	}
	batch := Candidate{Kind: BuildCache, IncludesShared: true, MaxUsedBytes: pruneBound(input.Snapshot.BuildCache, pruneBytes)}
	return slices.Concat(
		collapse(sorted(recreatable), now, batch),
		candidates(sorted(exited)),
		candidates(sorted(local)),
	)
}

func Expired(input Input, now time.Time, maxAge time.Duration) []Candidate {
	cutoff := now.Add(-maxAge)
	anonymous, rest := newInputState(input).tier1Items()
	var old []item
	for _, queued := range slices.Concat(anonymous, rest) {
		if queued.candidate.LastUsed.Before(cutoff) {
			old = append(old, queued)
		}
	}
	out := make([]Candidate, 0, len(old))
	hasCacheCandidate := false
	for _, queued := range sorted(old) {
		if queued.candidate.Kind != BuildCache {
			out = append(out, queued.candidate)
		} else if !hasCacheCandidate {
			out = append(out, Candidate{Kind: BuildCache, LastUsed: queued.candidate.LastUsed, Until: minTime(cutoff, input.PodStart)})
			hasCacheCandidate = true
		}
	}
	return out
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// pruneBound returns the unshared build cache a prune must leave so that it
// frees pruneBytes and no more, or 0 for no bound.
func pruneBound(records []inventory.CacheRecord, pruneBytes int64) int64 {
	if pruneBytes <= 0 {
		return 0
	}
	var unshared int64
	for _, record := range records {
		if !record.IsShared {
			unshared += record.Size
		}
	}
	if bound := unshared - pruneBytes; bound >= 1 {
		return bound
	}
	return 0
}

func Protected(input Input) Counts {
	state := newInputState(input)
	var counts Counts
	for _, image := range input.Snapshot.Images {
		_, isBeforeThisBuild := state.usedAt(input.Usage.Images, image.ID, time.Time{})
		switch {
		case state.imagesInUse[image.ID]:
			counts.ImagesInUse++
		case state.isImagePinned(image):
			counts.Pinned++
		case !isBeforeThisBuild:
			counts.ThisBuild++
		}
	}
	for _, volume := range input.Snapshot.Volumes {
		_, isBeforeThisBuild := state.usedAt(input.Usage.Volumes, volume.Name, time.Time{})
		switch {
		case state.volumesInUse[volume.Name]:
			counts.VolumesInUse++
		case state.isVolumePinned(volume):
			counts.Pinned++
		case !isBeforeThisBuild:
			counts.ThisBuild++
		}
	}
	for _, record := range input.Snapshot.BuildCache {
		if record.IsInUse {
			counts.BuildCacheInUse++
		}
	}
	counts.Containers = len(input.Snapshot.Containers)
	return counts
}
