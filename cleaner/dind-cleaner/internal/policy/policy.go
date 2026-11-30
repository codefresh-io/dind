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
	Until        time.Time // prune records last used before this
	All          bool      // include shared and internal records
	MaxUsedBytes int64     // stop once this much unshared cache is left; 0 prunes the whole batch
}

// Key identifies a candidate within a pass. A build-cache batch is the same
// batch whatever its bound.
type Key struct {
	Kind          Kind
	ID            string
	All           bool
	UntilUnixNano int64
}

func (c Candidate) Key() Key {
	key := Key{Kind: c.Kind, ID: c.ID}
	if c.Kind == BuildCache {
		key.All = c.All
		key.UntilUnixNano = c.Until.UnixNano()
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
	cand    Candidate
	created time.Time
	id      string
}

func compareItems(a, b item) int {
	if c := a.cand.LastUsed.Compare(b.cand.LastUsed); c != 0 {
		return c
	}
	if c := a.created.Compare(b.created); c != 0 {
		return c
	}
	return strings.Compare(a.id, b.id)
}

func sorted(items []item) []item {
	slices.SortFunc(items, compareItems)
	return items
}

func imageItem(img inventory.Image, used time.Time) item {
	return item{cand: Candidate{Kind: Image, ID: img.ID, Tags: img.Tags, LastUsed: used}, created: img.Created, id: img.ID}
}

func volumeItem(v inventory.Volume, used time.Time) item {
	return item{cand: Candidate{Kind: Volume, ID: v.Name, LastUsed: used}, created: v.Created, id: v.Name}
}

func recordItem(r inventory.CacheRecord) item {
	return item{cand: Candidate{Kind: BuildCache, LastUsed: r.LastUsed}, created: r.Created, id: r.ID}
}

func containerItem(c inventory.Container) item {
	return item{cand: Candidate{Kind: Container, ID: c.ID, LastUsed: c.Created, Volumes: c.Volumes}, created: c.Created, id: c.ID}
}

type state struct {
	in           Input
	imagesInUse  map[string]bool
	volumesInUse map[string]bool
}

func newState(in Input) state {
	s := state{in: in, imagesInUse: map[string]bool{}, volumesInUse: map[string]bool{}}
	for _, c := range in.Snapshot.Containers {
		s.imagesInUse[c.ImageID] = true
		for _, v := range c.Volumes {
			s.volumesInUse[v] = true
		}
	}
	return s
}

// usedAt returns the usage time and whether it is before this build. An item
// with no entry counts as this build and is dated thisBuild.
func (s state) usedAt(times map[string]time.Time, key string, thisBuild time.Time) (time.Time, bool) {
	t, ok := times[key]
	if !ok {
		return thisBuild, false
	}
	return t, t.Before(s.in.PodStart)
}

func (s state) imagePinned(img inventory.Image) bool {
	return s.in.KeepImages.Match(slices.Concat(img.Tags, img.Digests)...)
}

func (s state) volumePinned(v inventory.Volume) bool {
	return s.in.KeepVolumes.Match(v.Name)
}

func tier1Record(r inventory.CacheRecord, podStart time.Time) bool {
	return r.LastUsed.Before(podStart) && !r.InUse && !r.Shared && r.Type != inventory.CacheInternal && r.Type != inventory.CacheFrontend
}

// tier1Items returns the tier-1-eligible unreferenced anonymous volumes and,
// separately, the other tier-1-eligible items, both unsorted.
func (s state) tier1Items() (anonymous, rest []item) {
	for _, img := range s.in.Snapshot.Images {
		used, before := s.usedAt(s.in.Usage.Images, img.ID, time.Time{})
		if before && !s.imagesInUse[img.ID] && !s.imagePinned(img) {
			rest = append(rest, imageItem(img, used))
		}
	}
	for _, v := range s.in.Snapshot.Volumes {
		used, before := s.usedAt(s.in.Usage.Volumes, v.Name, time.Time{})
		if !before || s.volumesInUse[v.Name] || s.volumePinned(v) {
			continue
		}
		if v.Anonymous {
			anonymous = append(anonymous, volumeItem(v, used))
		} else {
			rest = append(rest, volumeItem(v, used))
		}
	}
	for _, r := range s.in.Snapshot.BuildCache {
		if tier1Record(r, s.in.PodStart) {
			rest = append(rest, recordItem(r))
		}
	}
	return anonymous, rest
}

func candidates(items []item) []Candidate {
	out := make([]Candidate, 0, len(items))
	for _, it := range items {
		out = append(out, it.cand)
	}
	return out
}

// collapse turns each run of consecutive cache records in a sorted queue into
// one build-cache candidate that prunes up to the next image or volume, or up
// to end when none follows. batch holds what all these candidates share.
func collapse(items []item, end time.Time, batch Candidate) []Candidate {
	out := make([]Candidate, 0, len(items))
	open := -1
	for _, it := range items {
		if it.cand.Kind == BuildCache {
			if open < 0 {
				batch.LastUsed = it.cand.LastUsed
				out = append(out, batch)
				open = len(out) - 1
			}
			continue
		}
		if open >= 0 {
			out[open].Until = it.cand.LastUsed
			open = -1
		}
		out = append(out, it.cand)
	}
	if open >= 0 {
		out[open].Until = end
	}
	return out
}

// Leftovers returns the containers created before this pod started, in the
// order Docker lists them. They are what an unclean shutdown left behind and
// may still run, so their removal is forced.
func Leftovers(in Input) []Candidate {
	var out []Candidate
	for _, c := range in.Snapshot.Containers {
		if c.Created.Before(in.PodStart) {
			leftover := containerItem(c).cand
			leftover.IsForced = true
			out = append(out, leftover)
		}
	}
	return out
}

// Tier1 returns the normal eviction queue. A build-cache prune in it is
// bounded to free pruneBytes; 0 leaves it unbounded.
func Tier1(in Input, pruneBytes int64) []Candidate {
	anonymous, rest := newState(in).tier1Items()
	batch := Candidate{Kind: BuildCache, MaxUsedBytes: pruneBound(in.Snapshot.BuildCache, pruneBytes)}
	return append(candidates(sorted(anonymous)), collapse(sorted(rest), in.PodStart, batch)...)
}

// Tier2 returns the emergency queue, least harmful first: this build's idle
// cache that can be recreated, then exited containers, then its images that
// exist only here. Its build-cache prunes are bounded like Tier1's.
func Tier2(in Input, now time.Time, pruneBytes int64) []Candidate {
	s := newState(in)
	var recreatable, exited, local []item
	for _, img := range in.Snapshot.Images {
		used, before := s.usedAt(in.Usage.Images, img.ID, now)
		if before || s.imagesInUse[img.ID] || s.imagePinned(img) {
			continue
		}
		if len(img.Digests) > 0 {
			recreatable = append(recreatable, imageItem(img, used))
		} else {
			local = append(local, imageItem(img, used))
		}
	}
	for _, v := range in.Snapshot.Volumes {
		used, before := s.usedAt(in.Usage.Volumes, v.Name, now)
		if v.Anonymous && !before && !s.volumesInUse[v.Name] && !s.volumePinned(v) {
			recreatable = append(recreatable, volumeItem(v, used))
		}
	}
	for _, r := range in.Snapshot.BuildCache {
		if !r.InUse {
			recreatable = append(recreatable, recordItem(r))
		}
	}
	for _, c := range in.Snapshot.Containers {
		if c.State == inventory.ContainerExited {
			exited = append(exited, containerItem(c))
		}
	}
	batch := Candidate{Kind: BuildCache, All: true, MaxUsedBytes: pruneBound(in.Snapshot.BuildCache, pruneBytes)}
	return slices.Concat(
		collapse(sorted(recreatable), now, batch),
		candidates(sorted(exited)),
		candidates(sorted(local)),
	)
}

func Expired(in Input, now time.Time, maxAge time.Duration) []Candidate {
	cutoff := now.Add(-maxAge)
	anonymous, rest := newState(in).tier1Items()
	var old []item
	for _, it := range slices.Concat(anonymous, rest) {
		if it.cand.LastUsed.Before(cutoff) {
			old = append(old, it)
		}
	}
	out := make([]Candidate, 0, len(old))
	cache := false
	for _, it := range sorted(old) {
		if it.cand.Kind != BuildCache {
			out = append(out, it.cand)
		} else if !cache {
			out = append(out, Candidate{Kind: BuildCache, LastUsed: it.cand.LastUsed, Until: minTime(cutoff, in.PodStart)})
			cache = true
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
	for _, r := range records {
		if !r.Shared {
			unshared += r.Size
		}
	}
	if bound := unshared - pruneBytes; bound >= 1 {
		return bound
	}
	return 0
}

func Protected(in Input) Counts {
	s := newState(in)
	var n Counts
	for _, img := range in.Snapshot.Images {
		_, before := s.usedAt(in.Usage.Images, img.ID, time.Time{})
		switch {
		case s.imagesInUse[img.ID]:
			n.ImagesInUse++
		case s.imagePinned(img):
			n.Pinned++
		case !before:
			n.ThisBuild++
		}
	}
	for _, v := range in.Snapshot.Volumes {
		_, before := s.usedAt(in.Usage.Volumes, v.Name, time.Time{})
		switch {
		case s.volumesInUse[v.Name]:
			n.VolumesInUse++
		case s.volumePinned(v):
			n.Pinned++
		case !before:
			n.ThisBuild++
		}
	}
	for _, r := range in.Snapshot.BuildCache {
		if r.InUse {
			n.BuildCacheInUse++
		}
	}
	n.Containers = len(in.Snapshot.Containers)
	return n
}
