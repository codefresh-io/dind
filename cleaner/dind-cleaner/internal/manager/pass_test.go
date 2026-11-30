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

func removals(f *fakeDocker) []string {
	var out []string
	for _, c := range f.calls {
		if c != "snapshot" && c != "containers" {
			out = append(out, c)
		}
	}
	return out
}

func count(calls []string, call string) int {
	n := 0
	for _, c := range calls {
		if c == call {
			n++
		}
	}
	return n
}

func addImage(m *Manager, f *fakeDocker, id string, usedAt time.Time, freed int64, digests ...string) {
	f.snap.Images = append(f.snap.Images, inventory.Image{ID: id, Digests: digests, Created: usedAt})
	m.d.Usage.TouchImage(id, usedAt)
	f.freed["image:"+id] = freed
}

// tick runs the Tick at the given second, counted from the first Tick at T0 + 1m.
func tick(m *Manager, clk *clock, second int) {
	tickCtx(context.Background(), m, clk, second)
}

func tickCtx(ctx context.Context, m *Manager, clk *clock, second int) {
	clk.t = T0.Add(time.Minute + time.Duration(second)*time.Second)
	m.Tick(ctx)
}

// endedAfter returns a context that ends once more than n removals were
// attempted. With a large n it stops a pass or sweep that would otherwise
// never end, so a regression fails instead of hanging.
func endedAfter(t *testing.T, f *fakeDocker, n int) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	attempts := 0
	f.onRemove = func() {
		if attempts++; attempts > n {
			cancel()
		}
	}
	return ctx
}

func wantRemovals(t *testing.T, f *fakeDocker, want ...string) {
	t.Helper()
	if got := removals(f); !slices.Equal(got, want) {
		t.Fatalf("removals = %q, want %q", got, want)
	}
}

func TestPassEvictsOldestUntilTarget(t *testing.T) {
	m, f, rec, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 150
	addImage(m, f, "A", at(-50), 60)
	addImage(m, f, "B", at(-40), 60)
	addImage(m, f, "C", at(-30), 60)

	tick(m, clk, 0)

	wantRemovals(t, f, "rm-image:A", "rm-image:B")
	want := report.Eviction{
		Kind: "image", ID: "A", LastUsed: at(-50), Tier: 1, Reason: report.BelowMinFree,
		FreedBytes: 60, FreeBefore: 150, FreeAfter: 210,
	}
	if !reflect.DeepEqual(rec.evicted[0], want) {
		t.Errorf("evicted[0] = %+v, want %+v", rec.evicted[0], want)
	}
	if len(rec.nothingLeft) != 0 {
		t.Errorf("nothingLeft = %+v, want none", rec.nothingLeft)
	}
}

func TestPassSkipsFailedRemoval(t *testing.T) {
	m, f, rec, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 150
	addImage(m, f, "A", at(-50), 60)
	addImage(m, f, "B", at(-40), 60)
	addImage(m, f, "C", at(-30), 60)
	f.fail["image:A"] = errors.New("conflict")

	tick(m, clk, 0)

	wantRemovals(t, f, "rm-image:A", "rm-image:B", "rm-image:C")
	if len(rec.evicted) != 2 {
		t.Errorf("evicted = %+v, want 2 evictions", rec.evicted)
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
			m, f, _, clk := newManager(t, nil)
			if strings.HasPrefix(tc.name, "tier 1") {
				f.disk.stat.FreeBytes = 150
				addImage(m, f, "A", at(-50), 30)
				addImage(m, f, "B", at(-40), 200)
			} else {
				f.disk.stat.FreeBytes = 90
				f.snap.Containers = []inventory.Container{{ID: "E", ImageID: "H", State: "exited", Created: at(0.5)}}
				f.freed["container:E"] = 10
				addImage(m, f, "H", at(0.5), 20, "registry.example/h@sha256:1")
				addImage(m, f, "L", at(0.5), 300)
			}
			f.stillListed = map[string]bool{tc.key: true}

			tickCtx(endedAfter(t, f, 10), m, clk, 0)

			wantRemovals(t, f, tc.want...)
		})
	}
}

func TestIdleAfterFailedRemovals(t *testing.T) {
	m, f, rec, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 150
	addImage(m, f, "A", at(-50), 60)
	addImage(m, f, "B", at(-40), 60)
	f.fail["image:A"] = errors.New("conflict")
	f.fail["image:B"] = errors.New("conflict")

	for s := 0; s < 30; s++ {
		tick(m, clk, s)
	}

	for _, call := range []string{"rm-image:A", "rm-image:B"} {
		if n := count(f.calls, call); n != 1 {
			t.Errorf("%s attempted %d times, want 1", call, n)
		}
	}
	if len(rec.nothingLeft) != 1 {
		t.Errorf("nothingLeft reported %d times, want 1", len(rec.nothingLeft))
	}
}

func TestPassBoundsBuildCachePrune(t *testing.T) {
	setup := func(t *testing.T) (*Manager, *fakeDocker, *recorder, *clock) {
		m, f, rec, clk := newManager(t, nil)
		f.disk.stat.FreeBytes = 150
		f.snap.BuildCache = []inventory.CacheRecord{
			{ID: "r1", Type: "regular", Size: 300, Created: at(-40), LastUsed: at(-40)},
			{ID: "r2", Type: "regular", Size: 300, Created: at(-35), LastUsed: at(-35)},
		}
		f.freed[pruneKey(docker.PruneOptions{Until: at(-10)})] = 100
		addImage(m, f, "B", at(-10), 100)
		return m, f, rec, clk
	}
	prune := fmt.Sprintf("prune until=%s all=false max=500", stamp(at(-10)))

	t.Run("prune", func(t *testing.T) {
		m, f, rec, clk := setup(t)

		tick(m, clk, 0)

		if got := removals(f); len(got) == 0 || got[0] != prune {
			t.Fatalf("removals = %q, want first %q", got, prune)
		}
		if got := rec.evicted[0]; got.Kind != "build-cache" || got.ID != "until "+stamp(at(-10)) {
			t.Errorf("evicted[0] = %+v, want build-cache until %s", got, stamp(at(-10)))
		}
	})

	t.Run("prune deletes nothing", func(t *testing.T) {
		m, f, rec, clk := setup(t)
		f.pruneNoop = true

		tick(m, clk, 0)

		wantRemovals(t, f, prune, "rm-image:B")
		if len(rec.evicted) != 1 || rec.evicted[0].ID != "B" {
			t.Errorf("evicted = %+v, want only B", rec.evicted)
		}
	})
}

func TestAnEmptyPruneIsNotLoggedAsAFailure(t *testing.T) {
	m, f, _, clk := newManager(t, nil)
	var log bytes.Buffer
	m.d.Logger = slog.New(slog.NewTextHandler(&log, nil))
	f.disk.stat.FreeBytes = 150
	f.snap.BuildCache = []inventory.CacheRecord{
		{ID: "r1", Type: "regular", Size: 300, Created: at(-40), LastUsed: at(-40)},
	}
	f.pruneNoop = true
	addImage(m, f, "B", at(-10), 100)
	f.fail["image:B"] = errors.New("conflict")

	tick(m, clk, 0)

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
	m, f, _, clk := newManager(t, func(o *Options) {
		o.Thresholds.Inodes = config.Triple{Min: 200, Target: 250, Emergency: 100}
		o.Thresholds.InodesActive = true
	})
	f.disk.stat.FreeBytes = 300
	f.disk.stat.TotalInodes, f.disk.stat.FreeInodes = 1000, 150
	f.snap.BuildCache = []inventory.CacheRecord{
		{ID: "r1", Type: "regular", Size: 300, Created: at(-40), LastUsed: at(-40)},
		{ID: "r2", Type: "regular", Size: 300, Created: at(-35), LastUsed: at(-35)},
	}

	tickCtx(endedAfter(t, f, 0), m, clk, 0)

	// 600 bytes of cache less the 50 between the minimum and the target.
	wantRemovals(t, f, fmt.Sprintf("prune until=%s all=false max=550", stamp(T0)))
}

func TestPassPrunesTheSameBatchAgainWhenABoundedPruneFallsShort(t *testing.T) {
	m, f, rec, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 150
	f.snap.BuildCache = []inventory.CacheRecord{
		{ID: "r1", Type: "regular", Size: 100, Created: at(-40), LastUsed: at(-40)},
		{ID: "r2", Type: "regular", Size: 100, Created: at(-35), LastUsed: at(-35)},
		{ID: "r3", Type: "regular", Size: 100, Created: at(-30), LastUsed: at(-30)},
	}
	// each prune frees less than the 100 bytes the first one was bounded for
	f.freed[pruneKey(docker.PruneOptions{Until: at(-10)})] = 60
	addImage(m, f, "B", at(-10), 100)

	tick(m, clk, 0)

	wantRemovals(t, f,
		fmt.Sprintf("prune until=%s all=false max=200", stamp(at(-10))),
		fmt.Sprintf("prune until=%s all=false max=160", stamp(at(-10))))
	if f.disk.stat.FreeBytes < 250 {
		t.Errorf("free = %d, want the target 250 met", f.disk.stat.FreeBytes)
	}
	if len(rec.evicted) != 2 || rec.evicted[0].Kind != "build-cache" || rec.evicted[1].Kind != "build-cache" {
		t.Errorf("evicted = %+v, want two build-cache evictions and image B kept", rec.evicted)
	}
}

func TestTier2UnlocksOnlyBelowEmergency(t *testing.T) {
	m, f, rec, clk := newManager(t, nil)
	addImage(m, f, "P", at(0.5), 80, "registry.example/p@sha256:1")

	f.disk.stat.FreeBytes = 150
	tick(m, clk, 0)
	wantRemovals(t, f)
	if len(rec.nothingLeft) != 1 {
		t.Fatalf("nothingLeft reported %d times, want 1", len(rec.nothingLeft))
	}

	f.disk.stat.FreeBytes = 90
	tick(m, clk, 1)
	wantRemovals(t, f, "rm-image:P")
	got := rec.evicted[0]
	if got.Tier != 2 || got.Reason != report.Emergency {
		t.Errorf("evicted[0] tier %d reason %q, want tier 2 reason %q", got.Tier, got.Reason, report.Emergency)
	}
	if got.FreeAfter != 170 {
		t.Errorf("evicted[0].FreeAfter = %d, want 170", got.FreeAfter)
	}
}

func TestTier2ContainerThenHeldImage(t *testing.T) {
	m, f, _, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 90
	f.snap.Containers = []inventory.Container{{ID: "E", ImageID: "H", State: "exited", Created: at(0.5)}}
	f.freed["container:E"] = 10
	addImage(m, f, "H", at(0.5), 60, "registry.example/h@sha256:1")
	addImage(m, f, "L", at(0.5), 100)

	tick(m, clk, 0)

	wantRemovals(t, f, "rm-container:E force=false", "rm-image:H")
	if !slices.ContainsFunc(f.snap.Images, func(img inventory.Image) bool { return img.ID == "L" }) {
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
			m, f, _, clk := newManager(t, func(o *Options) { o.Config.KeepVolumes = tc.keep })
			f.disk.stat.FreeBytes = 90
			f.snap.Volumes = []inventory.Volume{{Name: "keep-data", Created: at(0.5)}}
			f.snap.Containers = []inventory.Container{
				{ID: "E", ImageID: "sha256:e", State: "exited", Created: at(0.5), Volumes: []string{"keep-data"}},
			}
			f.freed["container:E"] = 80

			tick(m, clk, 0)

			wantRemovals(t, f, tc.want)
		})
	}
}

func TestDryRunRemovesNothing(t *testing.T) {
	m, f, rec, clk := newManager(t, func(o *Options) { o.Config.DryRun = true })
	f.disk.stat.FreeBytes = 150
	addImage(m, f, "A", at(-50), 60)
	addImage(m, f, "B", at(-40), 60)

	tick(m, clk, 0)

	wantRemovals(t, f)
	if len(rec.evicted) != 2 || rec.evicted[0].ID != "A" || rec.evicted[1].ID != "B" {
		t.Fatalf("evicted = %+v, want A then B", rec.evicted)
	}
	for _, e := range rec.evicted {
		if !e.DryRun || e.FreedBytes != 0 {
			t.Errorf("eviction %+v, want DryRun with FreedBytes 0", e)
		}
	}
	if len(rec.nothingLeft) != 1 {
		t.Errorf("nothingLeft reported %d times, want 1", len(rec.nothingLeft))
	}
	if n := count(f.calls, "snapshot"); n != 1 {
		t.Errorf("the dry-run pass took %d snapshots, want 1 for the whole queue", n)
	}

	for s := 1; s < 30; s++ {
		tick(m, clk, s)
	}
	if len(rec.evicted) != 2 {
		t.Errorf("evicted %d times after idle ticks, want 2", len(rec.evicted))
	}
}

func TestTerminationEndsPassAtTheRemovalInFlight(t *testing.T) {
	m, f, _, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 100
	addImage(m, f, "A", at(-50), 10)
	addImage(m, f, "B", at(-40), 10)
	addImage(m, f, "C", at(-30), 10)

	tickCtx(endedAfter(t, f, 0), m, clk, 0)

	wantRemovals(t, f, "rm-image:A")
}

func TestNoPassAfterTermination(t *testing.T) {
	m, f, _, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 150
	addImage(m, f, "A", at(-50), 100)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tickCtx(ctx, m, clk, 0)

	wantRemovals(t, f)
}

// newIdle sets up 150 bytes free with nothing evictable: image U is held by a running container.
func newIdle(t *testing.T) (*Manager, *fakeDocker, *recorder, *clock) {
	m, f, rec, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 150
	addImage(m, f, "U", at(0.5), 80)
	f.snap.Containers = []inventory.Container{{ID: "R", ImageID: "U", State: "running", Created: at(0.5)}}
	return m, f, rec, clk
}

func TestIdleDoesNotLoop(t *testing.T) {
	m, f, rec, clk := newIdle(t)

	var snapshotsAt []int
	for s := 0; s < 100; s++ {
		before := count(f.calls, "snapshot")
		tick(m, clk, s)
		for range count(f.calls, "snapshot") - before {
			snapshotsAt = append(snapshotsAt, s)
		}
	}

	if want := []int{0, 30, 60, 90}; !slices.Equal(snapshotsAt, want) {
		t.Errorf("snapshots at seconds %v, want %v", snapshotsAt, want)
	}
	if len(rec.nothingLeft) != 1 {
		t.Fatalf("nothingLeft reported %d times, want 1", len(rec.nothingLeft))
	}
	n := rec.nothingLeft[0]
	if n.Disk.FreeBytes != 150 || n.ImagesInUse != 1 || n.Containers != 1 {
		t.Errorf("nothingLeft[0] = %+v, want free 150, 1 image in use, 1 container", n)
	}
}

func TestIdleWakesOnEvent(t *testing.T) {
	m, f, _, clk := newIdle(t)
	for s := 0; s <= 5; s++ {
		tick(m, clk, s)
	}
	addImage(m, f, "A", at(-50), 10)
	m.Wake()
	wantRemovals(t, f)

	tick(m, clk, 6)

	wantRemovals(t, f, "rm-image:A")
}

func TestWakesAreSpacedByTheWakeRecheckInterval(t *testing.T) {
	m, f, _, clk := newManager(t, func(o *Options) { o.Config.WakeRecheckInterval = 5 * time.Second })
	f.disk.stat.FreeBytes = 150
	addImage(m, f, "U", at(0.5), 80)
	f.snap.Containers = []inventory.Container{{ID: "R", ImageID: "U", State: "running", Created: at(0.5)}}

	var snapshotsAt []int
	for s := 0; s < 12; s++ {
		before := count(f.calls, "snapshot")
		m.Wake()
		tick(m, clk, s)
		for range count(f.calls, "snapshot") - before {
			snapshotsAt = append(snapshotsAt, s)
		}
	}

	if want := []int{0, 5, 10}; !slices.Equal(snapshotsAt, want) {
		t.Errorf("with a wake before every tick, snapshots at seconds %v, want %v", snapshotsAt, want)
	}
}

func TestEmergencyCrossingIsNotSpaced(t *testing.T) {
	m, f, _, clk := newManager(t, func(o *Options) { o.Config.WakeRecheckInterval = 5 * time.Second })
	f.disk.stat.FreeBytes = 150
	addImage(m, f, "U", at(0.5), 80)
	f.snap.Containers = []inventory.Container{{ID: "R", ImageID: "U", State: "running", Created: at(0.5)}}
	tick(m, clk, 0)
	addImage(m, f, "H", at(0.5), 100, "registry.example/h@sha256:1")
	f.disk.stat.FreeBytes = 90

	tick(m, clk, 1)

	wantRemovals(t, f, "rm-image:H")
}

func TestALongPassIsNotDueAgainAtOnce(t *testing.T) {
	m, f, _, clk := newIdle(t)
	// Every clock reading is 12s after the last, so the pass takes longer
	// than the 30s idle recheck interval.
	clk.step = 12 * time.Second

	m.Tick(context.Background())
	m.Tick(context.Background())

	if n := count(f.calls, "snapshot"); n != 1 {
		t.Errorf("%d passes, want 1: the interval counts from the end of the pass", n)
	}
}

func TestIdleWakesOnceOnEmergencyCrossing(t *testing.T) {
	m, f, _, clk := newIdle(t)
	for s := 0; s <= 5; s++ {
		tick(m, clk, s)
	}
	f.disk.stat.FreeBytes = 90

	before := count(f.calls, "snapshot")
	tick(m, clk, 6)
	if n := count(f.calls, "snapshot") - before; n != 1 {
		t.Fatalf("Tick at 6s took %d snapshots, want 1", n)
	}

	before = count(f.calls, "snapshot")
	for s := 7; s <= 29; s++ {
		tick(m, clk, s)
	}
	if n := count(f.calls, "snapshot") - before; n != 0 {
		t.Errorf("Ticks at 7s..29s took %d snapshots, want 0", n)
	}
}

func TestIdleWakesAgainAfterEmergencyRecovers(t *testing.T) {
	m, f, _, clk := newIdle(t)
	f.disk.stat.FreeBytes = 90
	tick(m, clk, 0)

	f.disk.stat.FreeBytes = 150
	before := count(f.calls, "snapshot")
	tick(m, clk, 1)
	if n := count(f.calls, "snapshot") - before; n != 0 {
		t.Fatalf("Tick at 1s took %d snapshots, want 0", n)
	}

	f.disk.stat.FreeBytes = 90
	before = count(f.calls, "snapshot")
	tick(m, clk, 2)
	if n := count(f.calls, "snapshot") - before; n != 1 {
		t.Errorf("Tick at 2s took %d snapshots, want 1", n)
	}
}

func TestNoOpPruneDoesNotBlockOtherBuildCache(t *testing.T) {
	m, f, _, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 90
	f.snap.BuildCache = []inventory.CacheRecord{
		{ID: "r1", Type: "regular", Size: 300, Created: at(-40), LastUsed: at(-40)},
		{ID: "r2", Type: "regular", Size: 300, Created: at(0.5), LastUsed: at(0.5), Shared: true},
	}
	f.pruneNoopIf = func(o docker.PruneOptions) bool { return !o.All }
	f.freed[pruneKey(docker.PruneOptions{Until: at(1), All: true})] = 100

	tick(m, clk, 0)

	// tier 1 is 160 short of the target and tier 2 60 short of the emergency target; r1's 300 bytes are unshared
	wantRemovals(t, f,
		fmt.Sprintf("prune until=%s all=false max=140", stamp(T0)),
		fmt.Sprintf("prune until=%s all=true max=240", stamp(at(1))))
}

func TestPassTerminatesWithAdvancingClock(t *testing.T) {
	m, f, rec, clk := newManager(t, nil)
	clk.step = time.Second
	f.disk.stat.FreeBytes = 90
	f.pruneNoop = true
	f.snap.BuildCache = []inventory.CacheRecord{
		{ID: "r", Type: "regular", Size: 300, Created: at(0.5), LastUsed: at(0.5), Shared: true},
	}

	tickCtx(endedAfter(t, f, 10), m, clk, 0)

	prunes := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, "prune ") && strings.Contains(c, " all=true ") {
			prunes++
		}
	}
	if prunes != 1 {
		t.Errorf("calls = %q, want exactly one prune with all=true", f.calls)
	}
	if len(rec.nothingLeft) != 1 {
		t.Errorf("nothingLeft reported %d times, want 1", len(rec.nothingLeft))
	}
}

func TestLeavingIdleReportsAgain(t *testing.T) {
	m, f, rec, clk := newIdle(t)
	tick(m, clk, 0)

	f.disk.stat.FreeBytes = 300
	tick(m, clk, 1)
	f.disk.stat.FreeBytes = 150
	tick(m, clk, 2)

	if len(rec.nothingLeft) != 2 {
		t.Errorf("nothingLeft reported %d times, want 2", len(rec.nothingLeft))
	}
}

func TestTickSurvivesDockerError(t *testing.T) {
	m, f, rec, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 150
	f.snapErr = errors.New("daemon unavailable")

	tick(m, clk, 0)
	wantRemovals(t, f)
	if len(rec.nothingLeft) != 0 {
		t.Errorf("nothingLeft = %+v, want none", rec.nothingLeft)
	}

	f.snapErr = nil
	addImage(m, f, "A", at(-50), 100)
	tick(m, clk, 1)
	wantRemovals(t, f, "rm-image:A")
}

func TestTickSurvivesDiskError(t *testing.T) {
	m, f, _, clk := newManager(t, nil)
	f.disk.stat.FreeBytes = 150
	f.disk.err = errors.New("statfs failed")
	addImage(m, f, "A", at(-50), 100)

	tick(m, clk, 0)
	if len(f.calls) != 0 {
		t.Fatalf("calls = %q, want none", f.calls)
	}

	f.disk.err = nil
	tick(m, clk, 1)
	wantRemovals(t, f, "rm-image:A")
}

func TestWakeFromAnotherGoroutine(t *testing.T) {
	m, f, _, clk := newIdle(t)
	tick(m, clk, 0)
	addImage(m, f, "A", at(-50), 10)
	var wg sync.WaitGroup
	wg.Go(m.Wake)
	wg.Wait()

	tick(m, clk, 1)

	wantRemovals(t, f, "rm-image:A")
}
