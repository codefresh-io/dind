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
	"github.com/codefresh-io/dind-cleaner/internal/report"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

var T0 = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

func at(minutes float64) time.Time {
	return T0.Add(time.Duration(minutes * float64(time.Minute)))
}

func stamp(at time.Time) string {
	return at.UTC().Format(time.RFC3339Nano)
}

type fakeDocker struct {
	snapshot    inventory.Snapshot
	fail        map[string]error
	freed       map[string]int64
	snapErr     error
	isPruneNoop bool
	// pruneNoopIf, when set, makes only the prunes it matches delete nothing.
	pruneNoopIf func(docker.PruneOptions) bool
	// stillListed names the objects whose removal succeeds but that stay listed.
	stillListed map[string]bool
	calls       []string
	onRemove    func()
	disk        *fakeDisk
}

var _ Docker = (*fakeDocker)(nil)

type fakeDisk struct {
	stat disk.Stat
	err  error
}

func (fake *fakeDisk) read() (disk.Stat, error) {
	if fake.err != nil {
		return disk.Stat{}, fake.err
	}
	return fake.stat, nil
}

func (fake *fakeDocker) Snapshot(context.Context) (inventory.Snapshot, error) {
	fake.calls = append(fake.calls, "snapshot")
	if fake.snapErr != nil {
		return inventory.Snapshot{}, fake.snapErr
	}
	return inventory.Snapshot{
		Images:     slices.Clone(fake.snapshot.Images),
		Volumes:    slices.Clone(fake.snapshot.Volumes),
		BuildCache: slices.Clone(fake.snapshot.BuildCache),
		Containers: slices.Clone(fake.snapshot.Containers),
	}, nil
}

func (fake *fakeDocker) Containers(context.Context) ([]inventory.Container, error) {
	fake.calls = append(fake.calls, "containers")
	if fake.snapErr != nil {
		return nil, fake.snapErr
	}
	return slices.Clone(fake.snapshot.Containers), nil
}

func (fake *fakeDocker) ImagesByLabel(_ context.Context, label string) ([]inventory.Image, error) {
	fake.calls = append(fake.calls, "images-by-label:"+label)
	key, value, hasValue := strings.Cut(label, "=")
	var out []inventory.Image
	for _, image := range fake.snapshot.Images {
		labelValue, ok := image.Labels[key]
		if ok && (!hasValue || labelValue == value) {
			out = append(out, image)
		}
	}
	return out, nil
}

// remove records call, then fails with fail[key] or runs del and, when del
// deleted something, adds freed[key] to the fake disk.
func (fake *fakeDocker) remove(call, key string, del func() bool) error {
	fake.calls = append(fake.calls, call)
	if fake.onRemove != nil {
		fake.onRemove()
	}
	if err := fake.fail[key]; err != nil {
		return err
	}
	if fake.stillListed[key] {
		return nil
	}
	if del() {
		fake.disk.stat.FreeBytes += fake.freed[key]
	}
	return nil
}

func (fake *fakeDocker) RemoveImage(_ context.Context, id string) error {
	return fake.remove("rm-image:"+id, "image:"+id, func() bool {
		fake.snapshot.Images = slices.DeleteFunc(fake.snapshot.Images, func(image inventory.Image) bool { return image.ID == id })
		return true
	})
}

func (fake *fakeDocker) RemoveVolume(_ context.Context, name string) error {
	return fake.remove("rm-volume:"+name, "volume:"+name, func() bool {
		fake.snapshot.Volumes = slices.DeleteFunc(fake.snapshot.Volumes, func(volume inventory.Volume) bool { return volume.Name == name })
		return true
	})
}

func (fake *fakeDocker) RemoveContainer(_ context.Context, id string, options docker.RemoveContainerOptions) error {
	call := fmt.Sprintf("rm-container:%s force=%t", id, options.Force)
	if !options.RemoveVolumes {
		call += " keep-volumes"
	}
	return fake.remove(call, "container:"+id, func() bool {
		fake.snapshot.Containers = slices.DeleteFunc(fake.snapshot.Containers, func(container inventory.Container) bool { return container.ID == id })
		return true
	})
}

func (fake *fakeDocker) PruneBuildCache(_ context.Context, options docker.PruneOptions) (int, error) {
	call := fmt.Sprintf("prune until=%s all=%t max=%d", stamp(options.Until), options.All, options.MaxUsedBytes)
	deleted := 0
	err := fake.remove(call, pruneKey(options), func() bool {
		if fake.isPruneNoop || fake.pruneNoopIf != nil && fake.pruneNoopIf(options) {
			return false
		}
		// Like BuildKit, a bounded prune deletes the oldest records only until
		// the unshared total is within MaxUsedBytes.
		var unshared int64
		for _, record := range fake.snapshot.BuildCache {
			if !record.IsShared {
				unshared += record.Size
			}
		}
		byAge := slices.SortedFunc(slices.Values(fake.snapshot.BuildCache), func(a, b inventory.CacheRecord) int {
			return a.LastUsed.Compare(b.LastUsed)
		})
		gone := map[string]bool{}
		for _, record := range byAge {
			if !record.LastUsed.Before(options.Until) || options.MaxUsedBytes > 0 && unshared <= options.MaxUsedBytes {
				continue
			}
			gone[record.ID] = true
			if !record.IsShared {
				unshared -= record.Size
			}
		}
		fake.snapshot.BuildCache = slices.DeleteFunc(fake.snapshot.BuildCache, func(record inventory.CacheRecord) bool { return gone[record.ID] })
		deleted = len(gone)
		return deleted > 0
	})
	return deleted, err
}

func pruneKey(options docker.PruneOptions) string {
	return fmt.Sprintf("build-cache:%t:%s", options.All, stamp(options.Until))
}

func (fake *fakeDocker) PruneNetworks(context.Context) error {
	fake.calls = append(fake.calls, "prune-networks")
	return nil
}

type recorder struct {
	started     []report.StartSummary
	evicted     []report.Eviction
	nothingLeft []report.NothingLeft
	finished    []report.EndSummary
}

var _ report.Reporter = (*recorder)(nil)

func (recorder *recorder) Started(summary report.StartSummary) {
	recorder.started = append(recorder.started, summary)
}
func (recorder *recorder) Evicted(eviction report.Eviction) {
	recorder.evicted = append(recorder.evicted, eviction)
}
func (recorder *recorder) NothingLeft(nothingLeft report.NothingLeft) {
	recorder.nothingLeft = append(recorder.nothingLeft, nothingLeft)
}
func (recorder *recorder) Finished(summary report.EndSummary) {
	recorder.finished = append(recorder.finished, summary)
}

type clock struct {
	t    time.Time
	step time.Duration // opt-in: added to t after every reading
}

func (clock *clock) now() time.Time {
	t := clock.t
	clock.t = clock.t.Add(clock.step)
	return t
}

func newManager(t *testing.T, mutate func(*Options)) (*Manager, *fakeDocker, *recorder, *clock) {
	t.Helper()
	statDir := t.TempDir()
	options := Options{
		Config:     config.Config{IdleRecheckInterval: 30 * time.Second},
		Thresholds: config.DiskThresholds{Space: config.Thresholds{Min: 200, Target: 250, Emergency: 100}},
		PodStart:   T0,
		StatDir:    statDir,
		StatePath:  filepath.Join(statDir, "cleaner", "state.json"),
	}
	if mutate != nil {
		mutate(&options)
	}
	dataRoot := &fakeDisk{stat: disk.Stat{TotalBytes: 1000, FreeBytes: 1000}}
	fake := &fakeDocker{fail: map[string]error{}, freed: map[string]int64{}, disk: dataRoot}
	recorder := &recorder{}
	clock := &clock{t: T0.Add(time.Minute)}
	manager := New(options, Deps{
		Docker:   fake,
		Disk:     dataRoot.read,
		Usage:    usage.New(),
		Reporter: recorder,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:      clock.now,
	})
	return manager, fake, recorder, clock
}
