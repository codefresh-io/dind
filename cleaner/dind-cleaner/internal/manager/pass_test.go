package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/docker"
	"github.com/codefresh-io/dind-cleaner/internal/inventory"
	"github.com/codefresh-io/dind-cleaner/internal/report"
)

func removals(fake *fakeDocker) []string {
	var out []string
	for _, call := range fake.calls {
		if call != "snapshot" && call != "containers" {
			out = append(out, call)
		}
	}
	return out
}

func count(calls []string, call string) int {
	n := 0
	for _, made := range calls {
		if made == call {
			n++
		}
	}
	return n
}

func addImage(manager *Manager, fake *fakeDocker, id string, usedAt time.Time, freed int64, digests ...string) {
	fake.snapshot.Images = append(fake.snapshot.Images, inventory.Image{ID: id, Digests: digests, Created: usedAt})
	manager.usage.TouchImage(id, usedAt)
	fake.freed["image:"+id] = freed
}

// tick runs the Tick at the given second, counted from the first Tick at T0 + 1m.
func tick(manager *Manager, clock *clock, second int) {
	tickCtx(context.Background(), manager, clock, second)
}

func tickCtx(ctx context.Context, manager *Manager, clock *clock, second int) {
	clock.t = T0.Add(time.Minute + time.Duration(second)*time.Second)
	manager.Tick(ctx)
}

// endedAfter returns a context that ends once more than n removals were
// attempted. With a large n it stops a pass or sweep that would otherwise
// never end, so a regression fails instead of hanging.
func endedAfter(t *testing.T, fake *fakeDocker, n int) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	attempts := 0
	fake.onRemove = func() {
		if attempts++; attempts > n {
			cancel()
		}
	}
	return ctx
}

func wantRemovals(t *testing.T, fake *fakeDocker, want ...string) {
	t.Helper()
	if got := removals(fake); !slices.Equal(got, want) {
		t.Fatalf("removals = %q, want %q", got, want)
	}
}

func TestPassEvictsOldestUntilTarget(t *testing.T) {
	manager, fake, recorder, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 150
	addImage(manager, fake, "A", at(-50), 60)
	addImage(manager, fake, "B", at(-40), 60)
	addImage(manager, fake, "C", at(-30), 60)

	tick(manager, clock, 0)

	wantRemovals(t, fake, "rm-image:A", "rm-image:B")
	want := report.Eviction{
		Kind: "image", ID: "A", LastUsed: at(-50), Reason: report.BelowMinFree,
		FreedBytes: 60, FreeBefore: 150, FreeAfter: 210,
	}
	if !reflect.DeepEqual(recorder.evicted[0], want) {
		t.Errorf("evicted[0] = %+v, want %+v", recorder.evicted[0], want)
	}
	if len(recorder.nothingLeft) != 0 {
		t.Errorf("nothingLeft = %+v, want none", recorder.nothingLeft)
	}
}

func TestPassSkipsFailedRemoval(t *testing.T) {
	manager, fake, recorder, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 150
	addImage(manager, fake, "A", at(-50), 60)
	addImage(manager, fake, "B", at(-40), 60)
	addImage(manager, fake, "C", at(-30), 60)
	fake.fail["image:A"] = errors.New("conflict")

	tick(manager, clock, 0)

	wantRemovals(t, fake, "rm-image:A", "rm-image:B", "rm-image:C")
	if len(recorder.evicted) != 2 {
		t.Errorf("evicted = %+v, want 2 evictions", recorder.evicted)
	}
}

func TestPassEndsWhenARemovedObjectStaysListed(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		want      []string
	}{
		{"tier 1 image", "image:A", []string{"rm-image:A", "rm-image:B"}},
		{"tier 2 container", "container:E", []string{"rm-container:E force=false", "rm-image:L"}},
		{"tier 2 image", "image:H", []string{"rm-container:E force=false", "rm-image:H", "rm-image:L"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, fake, _, clock := newManager(t, nil)
			if strings.HasPrefix(tc.name, "tier 1") {
				fake.disk.stat.FreeBytes = 150
				addImage(manager, fake, "A", at(-50), 30)
				addImage(manager, fake, "B", at(-40), 200)
			} else {
				fake.disk.stat.FreeBytes = 90
				fake.snapshot.Containers = []inventory.Container{{ID: "E", ImageID: "H", State: "exited", Created: at(0.5)}}
				fake.freed["container:E"] = 10
				addImage(manager, fake, "H", at(0.5), 20, "registry.example/h@sha256:1")
				addImage(manager, fake, "L", at(0.5), 300)
			}
			fake.stillListed = map[string]bool{tc.key: true}

			tickCtx(endedAfter(t, fake, 10), manager, clock, 0)

			wantRemovals(t, fake, tc.want...)
		})
	}
}

func TestIdleAfterFailedRemovals(t *testing.T) {
	manager, fake, recorder, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 150
	addImage(manager, fake, "A", at(-50), 60)
	addImage(manager, fake, "B", at(-40), 60)
	fake.fail["image:A"] = errors.New("conflict")
	fake.fail["image:B"] = errors.New("conflict")

	for second := 0; second < 30; second++ {
		tick(manager, clock, second)
	}

	for _, call := range []string{"rm-image:A", "rm-image:B"} {
		if n := count(fake.calls, call); n != 1 {
			t.Errorf("%s attempted %d times, want 1", call, n)
		}
	}
	if len(recorder.nothingLeft) != 1 {
		t.Errorf("nothingLeft reported %d times, want 1", len(recorder.nothingLeft))
	}
}

func TestPassBoundsBuildCachePrune(t *testing.T) {
	setup := func(t *testing.T) (*Manager, *fakeDocker, *recorder, *clock) {
		manager, fake, recorder, clock := newManager(t, nil)
		fake.disk.stat.FreeBytes = 150
		fake.snapshot.BuildCache = []inventory.CacheRecord{
			{ID: "r1", Type: "regular", Size: 300, Created: at(-40), LastUsed: at(-40)},
			{ID: "r2", Type: "regular", Size: 300, Created: at(-35), LastUsed: at(-35)},
		}
		fake.freed[pruneKey(docker.PruneOptions{Until: at(-10)})] = 100
		addImage(manager, fake, "B", at(-10), 100)
		return manager, fake, recorder, clock
	}
	prune := fmt.Sprintf("prune until=%s all=false max=500", stamp(at(-10)))

	t.Run("prune", func(t *testing.T) {
		manager, fake, recorder, clock := setup(t)

		tick(manager, clock, 0)

		if got := removals(fake); len(got) == 0 || got[0] != prune {
			t.Fatalf("removals = %q, want first %q", got, prune)
		}
		if got := recorder.evicted[0]; got.Kind != "build-cache" || got.ID != "until "+stamp(at(-10)) {
			t.Errorf("evicted[0] = %+v, want build-cache until %s", got, stamp(at(-10)))
		}
	})

	t.Run("prune deletes nothing", func(t *testing.T) {
		manager, fake, recorder, clock := setup(t)
		fake.isPruneNoop = true

		tick(manager, clock, 0)

		wantRemovals(t, fake, prune, "rm-image:B")
		if len(recorder.evicted) != 1 || recorder.evicted[0].ID != "B" {
			t.Errorf("evicted = %+v, want only B", recorder.evicted)
		}
	})
}

func TestAnEmptyPruneIsNotLoggedAsAFailure(t *testing.T) {
	manager, fake, _, clock := newManager(t, nil)
	var log bytes.Buffer
	manager.logger = slog.New(slog.NewTextHandler(&log, nil))
	fake.disk.stat.FreeBytes = 150
	fake.snapshot.BuildCache = []inventory.CacheRecord{
		{ID: "r1", Type: "regular", Size: 300, Created: at(-40), LastUsed: at(-40)},
	}
	fake.isPruneNoop = true
	addImage(manager, fake, "B", at(-10), 100)
	fake.fail["image:B"] = errors.New("conflict")

	tick(manager, clock, 0)

	for _, want := range []string{
		`level=INFO msg="build-cache prune deleted nothing; skipping the batch for this pass"`,
		`level=WARN msg="eviction failed; skipping it for this pass" kind=image id=B`,
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log has no %s:\n%s", want, log.String())
		}
	}
	if n := strings.Count(log.String(), "eviction failed"); n != 1 {
		t.Errorf("%d evictions logged as failed, want only the image:\n%s", n, log.String())
	}
}

func TestPassBoundsBuildCachePruneWhenOnlyInodesAreShort(t *testing.T) {
	manager, fake, _, clock := newManager(t, func(options *Options) {
		options.Thresholds.Inodes = config.Thresholds{Min: 200, Target: 250, Emergency: 100}
		options.Thresholds.HasInodes = true
	})
	fake.disk.stat.FreeBytes = 300
	fake.disk.stat.TotalInodes, fake.disk.stat.FreeInodes = 1000, 150
	fake.snapshot.BuildCache = []inventory.CacheRecord{
		{ID: "r1", Type: "regular", Size: 300, Created: at(-40), LastUsed: at(-40)},
		{ID: "r2", Type: "regular", Size: 300, Created: at(-35), LastUsed: at(-35)},
	}

	tickCtx(endedAfter(t, fake, 0), manager, clock, 0)

	// 600 bytes of cache less the 50 between the minimum and the target.
	wantRemovals(t, fake, fmt.Sprintf("prune until=%s all=false max=550", stamp(T0)))
}

func TestPassPrunesTheSameBatchAgainWhenABoundedPruneFallsShort(t *testing.T) {
	manager, fake, recorder, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 150
	fake.snapshot.BuildCache = []inventory.CacheRecord{
		{ID: "r1", Type: "regular", Size: 100, Created: at(-40), LastUsed: at(-40)},
		{ID: "r2", Type: "regular", Size: 100, Created: at(-35), LastUsed: at(-35)},
		{ID: "r3", Type: "regular", Size: 100, Created: at(-30), LastUsed: at(-30)},
	}
	// each prune frees less than the 100 bytes the first one was bounded for
	fake.freed[pruneKey(docker.PruneOptions{Until: at(-10)})] = 60
	addImage(manager, fake, "B", at(-10), 100)

	tick(manager, clock, 0)

	wantRemovals(t, fake,
		fmt.Sprintf("prune until=%s all=false max=200", stamp(at(-10))),
		fmt.Sprintf("prune until=%s all=false max=160", stamp(at(-10))))
	if fake.disk.stat.FreeBytes < 250 {
		t.Errorf("free = %d, want the target 250 met", fake.disk.stat.FreeBytes)
	}
	if len(recorder.evicted) != 2 || recorder.evicted[0].Kind != "build-cache" || recorder.evicted[1].Kind != "build-cache" {
		t.Errorf("evicted = %+v, want two build-cache evictions and image B kept", recorder.evicted)
	}
}

func TestTier2UnlocksOnlyBelowEmergency(t *testing.T) {
	manager, fake, recorder, clock := newManager(t, nil)
	addImage(manager, fake, "P", at(0.5), 80, "registry.example/p@sha256:1")

	fake.disk.stat.FreeBytes = 150
	tick(manager, clock, 0)
	wantRemovals(t, fake)
	if len(recorder.nothingLeft) != 1 {
		t.Fatalf("nothingLeft reported %d times, want 1", len(recorder.nothingLeft))
	}

	fake.disk.stat.FreeBytes = 90
	tick(manager, clock, 1)
	wantRemovals(t, fake, "rm-image:P")
	got := recorder.evicted[0]
	if got.Reason != report.Emergency {
		t.Errorf("evicted[0] reason %q, want %q", got.Reason, report.Emergency)
	}
	if got.FreeAfter != 170 {
		t.Errorf("evicted[0].FreeAfter = %d, want 170", got.FreeAfter)
	}
}

func TestTier2ContainerThenHeldImage(t *testing.T) {
	manager, fake, _, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 90
	fake.snapshot.Containers = []inventory.Container{{ID: "E", ImageID: "H", State: "exited", Created: at(0.5)}}
	fake.freed["container:E"] = 10
	addImage(manager, fake, "H", at(0.5), 60, "registry.example/h@sha256:1")
	addImage(manager, fake, "L", at(0.5), 100)

	tick(manager, clock, 0)

	wantRemovals(t, fake, "rm-container:E force=false", "rm-image:H")
	if !slices.ContainsFunc(fake.snapshot.Images, func(image inventory.Image) bool { return image.ID == "L" }) {
		t.Errorf("image L was removed")
	}
}

func TestContainerWithPinnedVolumeKeepsVolumes(t *testing.T) {
	for _, tc := range []struct {
		name string
		keep config.Patterns
		want string
	}{
		{"pinned", config.Patterns{"keep-*"}, "rm-container:E force=false keep-volumes"},
		{"not pinned", nil, "rm-container:E force=false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, fake, _, clock := newManager(t, func(options *Options) { options.Config.KeepVolumes = tc.keep })
			fake.disk.stat.FreeBytes = 90
			fake.snapshot.Volumes = []inventory.Volume{{Name: "keep-data", Created: at(0.5)}}
			fake.snapshot.Containers = []inventory.Container{
				{ID: "E", ImageID: "sha256:e", State: "exited", Created: at(0.5), Volumes: []string{"keep-data"}},
			}
			fake.freed["container:E"] = 80

			tick(manager, clock, 0)

			wantRemovals(t, fake, tc.want)
		})
	}
}

func TestDryRunRemovesNothing(t *testing.T) {
	manager, fake, recorder, clock := newManager(t, func(options *Options) { options.Config.IsDryRun = true })
	fake.disk.stat.FreeBytes = 150
	addImage(manager, fake, "A", at(-50), 60)
	addImage(manager, fake, "B", at(-40), 60)

	tick(manager, clock, 0)

	wantRemovals(t, fake)
	if len(recorder.evicted) != 2 || recorder.evicted[0].ID != "A" || recorder.evicted[1].ID != "B" {
		t.Fatalf("evicted = %+v, want A then B", recorder.evicted)
	}
	for _, eviction := range recorder.evicted {
		if !eviction.IsDryRun || eviction.FreedBytes != 0 {
			t.Errorf("eviction %+v, want DryRun with FreedBytes 0", eviction)
		}
	}
	if len(recorder.nothingLeft) != 1 {
		t.Errorf("nothingLeft reported %d times, want 1", len(recorder.nothingLeft))
	}
	if n := count(fake.calls, "snapshot"); n != 1 {
		t.Errorf("the dry-run pass took %d snapshots, want 1 for the whole queue", n)
	}

	for second := 1; second < 30; second++ {
		tick(manager, clock, second)
	}
	if len(recorder.evicted) != 2 {
		t.Errorf("evicted %d times after idle ticks, want 2", len(recorder.evicted))
	}
}

func TestTerminationEndsPassAtTheRemovalInFlight(t *testing.T) {
	manager, fake, _, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 100
	addImage(manager, fake, "A", at(-50), 10)
	addImage(manager, fake, "B", at(-40), 10)
	addImage(manager, fake, "C", at(-30), 10)

	tickCtx(endedAfter(t, fake, 0), manager, clock, 0)

	wantRemovals(t, fake, "rm-image:A")
}

func TestNoPassAfterTermination(t *testing.T) {
	manager, fake, _, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 150
	addImage(manager, fake, "A", at(-50), 100)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tickCtx(ctx, manager, clock, 0)

	wantRemovals(t, fake)
}

// newIdle sets up 150 bytes free with nothing evictable: image U is held by a running container.
func newIdle(t *testing.T) (*Manager, *fakeDocker, *recorder, *clock) {
	manager, fake, recorder, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 150
	addImage(manager, fake, "U", at(0.5), 80)
	fake.snapshot.Containers = []inventory.Container{{ID: "R", ImageID: "U", State: "running", Created: at(0.5)}}
	return manager, fake, recorder, clock
}

func TestIdleDoesNotLoop(t *testing.T) {
	manager, fake, recorder, clock := newIdle(t)

	var snapshotsAt []int
	for second := 0; second < 100; second++ {
		before := count(fake.calls, "snapshot")
		tick(manager, clock, second)
		for range count(fake.calls, "snapshot") - before {
			snapshotsAt = append(snapshotsAt, second)
		}
	}

	if want := []int{0, 30, 60, 90}; !slices.Equal(snapshotsAt, want) {
		t.Errorf("snapshots at seconds %v, want %v", snapshotsAt, want)
	}
	if len(recorder.nothingLeft) != 1 {
		t.Fatalf("nothingLeft reported %d times, want 1", len(recorder.nothingLeft))
	}
	nothingLeft := recorder.nothingLeft[0]
	if nothingLeft.Disk.FreeBytes != 150 || nothingLeft.Counts.ImagesInUse != 1 || nothingLeft.Counts.Containers != 1 {
		t.Errorf("nothingLeft[0] = %+v, want free 150, 1 image in use, 1 container", nothingLeft)
	}
}

func TestIdleWakesOnEvent(t *testing.T) {
	manager, fake, _, clock := newIdle(t)
	for second := 0; second <= 5; second++ {
		tick(manager, clock, second)
	}
	addImage(manager, fake, "A", at(-50), 10)
	manager.Wake()
	wantRemovals(t, fake)

	tick(manager, clock, 6)

	wantRemovals(t, fake, "rm-image:A")
}

func TestWakesAreSpacedByTheWakeRecheckInterval(t *testing.T) {
	manager, fake, _, clock := newManager(t, func(options *Options) { options.Config.WakeRecheckInterval = 5 * time.Second })
	fake.disk.stat.FreeBytes = 150
	addImage(manager, fake, "U", at(0.5), 80)
	fake.snapshot.Containers = []inventory.Container{{ID: "R", ImageID: "U", State: "running", Created: at(0.5)}}

	var snapshotsAt []int
	for second := 0; second < 12; second++ {
		before := count(fake.calls, "snapshot")
		manager.Wake()
		tick(manager, clock, second)
		for range count(fake.calls, "snapshot") - before {
			snapshotsAt = append(snapshotsAt, second)
		}
	}

	if want := []int{0, 5, 10}; !slices.Equal(snapshotsAt, want) {
		t.Errorf("with a wake before every tick, snapshots at seconds %v, want %v", snapshotsAt, want)
	}
}

func TestEmergencyCrossingIsNotSpaced(t *testing.T) {
	manager, fake, _, clock := newManager(t, func(options *Options) { options.Config.WakeRecheckInterval = 5 * time.Second })
	fake.disk.stat.FreeBytes = 150
	addImage(manager, fake, "U", at(0.5), 80)
	fake.snapshot.Containers = []inventory.Container{{ID: "R", ImageID: "U", State: "running", Created: at(0.5)}}
	tick(manager, clock, 0)
	addImage(manager, fake, "H", at(0.5), 100, "registry.example/h@sha256:1")
	fake.disk.stat.FreeBytes = 90

	tick(manager, clock, 1)

	wantRemovals(t, fake, "rm-image:H")
}

func TestALongPassIsNotDueAgainAtOnce(t *testing.T) {
	manager, fake, _, clock := newIdle(t)
	// Every clock reading is 12s after the last, so the pass takes longer
	// than the 30s idle recheck interval.
	clock.step = 12 * time.Second

	manager.Tick(context.Background())
	manager.Tick(context.Background())

	if n := count(fake.calls, "snapshot"); n != 1 {
		t.Errorf("%d passes, want 1: the interval counts from the end of the pass", n)
	}
}

func TestIdleWakesOnceOnEmergencyCrossing(t *testing.T) {
	manager, fake, _, clock := newIdle(t)
	for second := 0; second <= 5; second++ {
		tick(manager, clock, second)
	}
	fake.disk.stat.FreeBytes = 90

	before := count(fake.calls, "snapshot")
	tick(manager, clock, 6)
	if n := count(fake.calls, "snapshot") - before; n != 1 {
		t.Fatalf("Tick at 6s took %d snapshots, want 1", n)
	}

	before = count(fake.calls, "snapshot")
	for second := 7; second <= 29; second++ {
		tick(manager, clock, second)
	}
	if n := count(fake.calls, "snapshot") - before; n != 0 {
		t.Errorf("Ticks at 7s..29s took %d snapshots, want 0", n)
	}
}

func TestIdleWakesAgainAfterEmergencyRecovers(t *testing.T) {
	manager, fake, _, clock := newIdle(t)
	fake.disk.stat.FreeBytes = 90
	tick(manager, clock, 0)

	fake.disk.stat.FreeBytes = 150
	before := count(fake.calls, "snapshot")
	tick(manager, clock, 1)
	if n := count(fake.calls, "snapshot") - before; n != 0 {
		t.Fatalf("Tick at 1s took %d snapshots, want 0", n)
	}

	fake.disk.stat.FreeBytes = 90
	before = count(fake.calls, "snapshot")
	tick(manager, clock, 2)
	if n := count(fake.calls, "snapshot") - before; n != 1 {
		t.Errorf("Tick at 2s took %d snapshots, want 1", n)
	}
}

func TestNoOpPruneDoesNotBlockOtherBuildCache(t *testing.T) {
	manager, fake, _, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 90
	fake.snapshot.BuildCache = []inventory.CacheRecord{
		{ID: "r1", Type: "regular", Size: 300, Created: at(-40), LastUsed: at(-40)},
		{ID: "r2", Type: "regular", Size: 300, Created: at(0.5), LastUsed: at(0.5), IsShared: true},
	}
	fake.pruneNoopIf = func(options docker.PruneOptions) bool { return !options.All }
	fake.freed[pruneKey(docker.PruneOptions{Until: at(1), All: true})] = 100

	tick(manager, clock, 0)

	// tier 1 is 160 short of the target and tier 2 60 short of the emergency target; r1's 300 bytes are unshared
	wantRemovals(t, fake,
		fmt.Sprintf("prune until=%s all=false max=140", stamp(T0)),
		fmt.Sprintf("prune until=%s all=true max=240", stamp(at(1))))
}

func TestPassTerminatesWithAdvancingClock(t *testing.T) {
	manager, fake, recorder, clock := newManager(t, nil)
	clock.step = time.Second
	fake.disk.stat.FreeBytes = 90
	fake.isPruneNoop = true
	fake.snapshot.BuildCache = []inventory.CacheRecord{
		{ID: "r", Type: "regular", Size: 300, Created: at(0.5), LastUsed: at(0.5), IsShared: true},
	}

	tickCtx(endedAfter(t, fake, 10), manager, clock, 0)

	prunes := 0
	for _, call := range fake.calls {
		if strings.HasPrefix(call, "prune ") && strings.Contains(call, " all=true ") {
			prunes++
		}
	}
	if prunes != 1 {
		t.Errorf("calls = %q, want exactly one prune with all=true", fake.calls)
	}
	if len(recorder.nothingLeft) != 1 {
		t.Errorf("nothingLeft reported %d times, want 1", len(recorder.nothingLeft))
	}
}

func TestLeavingIdleReportsAgain(t *testing.T) {
	manager, fake, recorder, clock := newIdle(t)
	tick(manager, clock, 0)

	fake.disk.stat.FreeBytes = 300
	tick(manager, clock, 1)
	fake.disk.stat.FreeBytes = 150
	tick(manager, clock, 2)

	if len(recorder.nothingLeft) != 2 {
		t.Errorf("nothingLeft reported %d times, want 2", len(recorder.nothingLeft))
	}
}

func TestTickSurvivesDockerError(t *testing.T) {
	manager, fake, recorder, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 150
	fake.snapErr = errors.New("daemon unavailable")

	tick(manager, clock, 0)
	wantRemovals(t, fake)
	if len(recorder.nothingLeft) != 0 {
		t.Errorf("nothingLeft = %+v, want none", recorder.nothingLeft)
	}

	fake.snapErr = nil
	addImage(manager, fake, "A", at(-50), 100)
	tick(manager, clock, 1)
	wantRemovals(t, fake, "rm-image:A")
}

func TestTickSurvivesDiskError(t *testing.T) {
	manager, fake, _, clock := newManager(t, nil)
	fake.disk.stat.FreeBytes = 150
	fake.disk.err = errors.New("statfs failed")
	addImage(manager, fake, "A", at(-50), 100)

	tick(manager, clock, 0)
	if len(fake.calls) != 0 {
		t.Fatalf("calls = %q, want none", fake.calls)
	}

	fake.disk.err = nil
	tick(manager, clock, 1)
	wantRemovals(t, fake, "rm-image:A")
}

func TestWakeFromAnotherGoroutine(t *testing.T) {
	manager, fake, _, clock := newIdle(t)
	tick(manager, clock, 0)
	addImage(manager, fake, "A", at(-50), 10)
	var wg sync.WaitGroup
	wg.Go(manager.Wake)
	wg.Wait()

	tick(manager, clock, 1)

	wantRemovals(t, fake, "rm-image:A")
}
