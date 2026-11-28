package manager

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
	"github.com/codefresh-io/dind-cleaner/internal/docker"
	"github.com/codefresh-io/dind-cleaner/internal/inventory"
	"github.com/codefresh-io/dind-cleaner/internal/policy"
	"github.com/codefresh-io/dind-cleaner/internal/report"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

var T0 = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

func at(minutes float64) time.Time {
	return T0.Add(time.Duration(minutes * float64(time.Minute)))
}

func stamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

type fakeDocker struct {
	snap      inventory.Snapshot
	fail      map[string]error
	freed     map[string]int64
	snapErr   error
	pruneNoop bool
	// pruneNoopIf, when set, makes only the prunes it matches delete nothing.
	pruneNoopIf func(docker.PruneOptions) bool
	// stillListed names the objects whose removal succeeds but that stay listed.
	stillListed map[string]bool
	calls       []string
	onRemove    func()
	disk        *fakeDisk
}

var _ docker.API = (*fakeDocker)(nil)

type fakeDisk struct {
	stat disk.Stat
	err  error
}

func (d *fakeDisk) read() (disk.Stat, error) {
	if d.err != nil {
		return disk.Stat{}, d.err
	}
	return d.stat, nil
}

func (f *fakeDocker) Snapshot(context.Context) (inventory.Snapshot, error) {
	f.calls = append(f.calls, "snapshot")
	if f.snapErr != nil {
		return inventory.Snapshot{}, f.snapErr
	}
	return inventory.Snapshot{
		Images:     slices.Clone(f.snap.Images),
		Volumes:    slices.Clone(f.snap.Volumes),
		BuildCache: slices.Clone(f.snap.BuildCache),
		Containers: slices.Clone(f.snap.Containers),
	}, nil
}

func (f *fakeDocker) Containers(context.Context) ([]inventory.Container, error) {
	f.calls = append(f.calls, "containers")
	if f.snapErr != nil {
		return nil, f.snapErr
	}
	return slices.Clone(f.snap.Containers), nil
}

func (f *fakeDocker) ContainerImage(_ context.Context, id string) (string, error) {
	for _, c := range f.snap.Containers {
		if c.ID == id {
			return c.ImageID, nil
		}
	}
	return "", fmt.Errorf("container %s not found", id)
}

func (f *fakeDocker) ImageID(_ context.Context, ref string) (string, error) {
	for _, img := range f.snap.Images {
		if img.ID == ref || slices.Contains(img.Tags, ref) {
			return img.ID, nil
		}
	}
	return "", fmt.Errorf("image %s not found", ref)
}

func (f *fakeDocker) ImagesByLabel(_ context.Context, label string) ([]inventory.Image, error) {
	f.calls = append(f.calls, "images-by-label:"+label)
	key, value, hasValue := strings.Cut(label, "=")
	var out []inventory.Image
	for _, img := range f.snap.Images {
		v, ok := img.Labels[key]
		if ok && (!hasValue || v == value) {
			out = append(out, img)
		}
	}
	return out, nil
}

// remove records call, then fails with fail[key] or runs del and, when del
// deleted something, adds freed[key] to the fake disk.
func (f *fakeDocker) remove(call, key string, del func() bool) error {
	f.calls = append(f.calls, call)
	if f.onRemove != nil {
		f.onRemove()
	}
	if err := f.fail[key]; err != nil {
		return err
	}
	if f.stillListed[key] {
		return nil
	}
	if del() {
		f.disk.stat.FreeBytes += f.freed[key]
	}
	return nil
}

func (f *fakeDocker) RemoveImage(_ context.Context, id string) error {
	return f.remove("rm-image:"+id, "image:"+id, func() bool {
		f.snap.Images = slices.DeleteFunc(f.snap.Images, func(img inventory.Image) bool { return img.ID == id })
		return true
	})
}

func (f *fakeDocker) RemoveVolume(_ context.Context, name string) error {
	return f.remove("rm-volume:"+name, "volume:"+name, func() bool {
		f.snap.Volumes = slices.DeleteFunc(f.snap.Volumes, func(v inventory.Volume) bool { return v.Name == name })
		return true
	})
}

func (f *fakeDocker) RemoveContainer(_ context.Context, id string, force, removeVolumes bool) error {
	call := fmt.Sprintf("rm-container:%s force=%t", id, force)
	if !removeVolumes {
		call += " keep-volumes"
	}
	return f.remove(call, "container:"+id, func() bool {
		f.snap.Containers = slices.DeleteFunc(f.snap.Containers, func(c inventory.Container) bool { return c.ID == id })
		return true
	})
}

func (f *fakeDocker) PruneBuildCache(_ context.Context, o docker.PruneOptions) (int, error) {
	call := fmt.Sprintf("prune until=%s all=%t max=%d", stamp(o.Until), o.All, o.MaxUsedBytes)
	deleted := 0
	err := f.remove(call, pruneKey(o), func() bool {
		if f.pruneNoop || f.pruneNoopIf != nil && f.pruneNoopIf(o) {
			return false
		}
		// Like BuildKit, a bounded prune deletes the oldest records only until
		// the unshared total is within MaxUsedBytes.
		var unshared int64
		for _, r := range f.snap.BuildCache {
			if !r.Shared {
				unshared += r.Size
			}
		}
		byAge := slices.SortedFunc(slices.Values(f.snap.BuildCache), func(a, b inventory.CacheRecord) int {
			return a.LastUsed.Compare(b.LastUsed)
		})
		gone := map[string]bool{}
		for _, r := range byAge {
			if !r.LastUsed.Before(o.Until) || o.MaxUsedBytes > 0 && unshared <= o.MaxUsedBytes {
				continue
			}
			gone[r.ID] = true
			if !r.Shared {
				unshared -= r.Size
			}
		}
		f.snap.BuildCache = slices.DeleteFunc(f.snap.BuildCache, func(r inventory.CacheRecord) bool { return gone[r.ID] })
		deleted = len(gone)
		return deleted > 0
	})
	return deleted, err
}

func pruneKey(o docker.PruneOptions) string {
	return policy.Candidate{Kind: policy.BuildCache, Until: o.Until, All: o.All}.Key()
}

func (f *fakeDocker) PruneNetworks(context.Context) error {
	f.calls = append(f.calls, "prune-networks")
	return nil
}

type recorder struct {
	started     []report.StartSummary
	evicted     []report.Eviction
	nothingLeft []report.NothingLeft
	finished    []report.EndSummary
}

var _ report.Reporter = (*recorder)(nil)

func (r *recorder) Started(s report.StartSummary)    { r.started = append(r.started, s) }
func (r *recorder) Evicted(e report.Eviction)        { r.evicted = append(r.evicted, e) }
func (r *recorder) NothingLeft(n report.NothingLeft) { r.nothingLeft = append(r.nothingLeft, n) }
func (r *recorder) Finished(s report.EndSummary)     { r.finished = append(r.finished, s) }

type clock struct {
	t    time.Time
	step time.Duration // opt-in: added to t after every reading
}

func (c *clock) now() time.Time {
	t := c.t
	c.t = c.t.Add(c.step)
	return t
}

func newManager(t *testing.T, mutate func(*Options)) (*Manager, *fakeDocker, *recorder, *clock) {
	t.Helper()
	statDir := t.TempDir()
	o := Options{
		Config:     config.Config{IdleRecheckInterval: 30 * time.Second},
		Thresholds: config.Thresholds{Space: config.Triple{Min: 200, Target: 250, Emergency: 100}},
		PodStart:   T0,
		StatDir:    statDir,
		StatePath:  filepath.Join(statDir, "cleaner", "state.json"),
	}
	if mutate != nil {
		mutate(&o)
	}
	fd := &fakeDisk{stat: disk.Stat{TotalBytes: 1000, FreeBytes: 1000}}
	f := &fakeDocker{fail: map[string]error{}, freed: map[string]int64{}, disk: fd}
	rec := &recorder{}
	clk := &clock{t: T0.Add(time.Minute)}
	m := New(o, Deps{
		Docker:   f,
		Disk:     fd.read,
		Usage:    usage.New(),
		Reporter: rec,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:      clk.now,
	})
	return m, f, rec, clk
}
