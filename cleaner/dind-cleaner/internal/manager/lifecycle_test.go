package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/inventory"
	"github.com/codefresh-io/dind-cleaner/internal/report"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

const exportingLabel = "io.codefresh.operationName=Exporting volume data"

func startup(t *testing.T, manager *Manager, meta usage.Meta) {
	t.Helper()
	if err := manager.Startup(context.Background(), meta); err != nil {
		t.Fatalf("Startup: %v", err)
	}
}

func destructive(fake *fakeDocker) []string {
	var out []string
	for _, call := range fake.calls {
		if strings.HasPrefix(call, "rm-") || strings.HasPrefix(call, "prune") {
			out = append(out, call)
		}
	}
	return out
}

func TestStartupDatesUnknownItems(t *testing.T) {
	for _, tc := range []struct {
		name string
		meta usage.Meta
		want time.Time
	}{
		{"no state", usage.Meta{}, T0.Add(-time.Second)},
		{"restart in the same pod", usage.Meta{IsFound: true, PodStart: T0}, T0.Add(time.Minute)},
		{"state from an earlier pod", usage.Meta{IsFound: true, PodStart: T0.Add(-time.Hour)}, T0.Add(-time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, fake, _, _ := newManager(t, nil)
			fake.snapshot.Images = []inventory.Image{{ID: "A", Created: T0.Add(-time.Hour)}}

			startup(t, manager, tc.meta)

			if got := manager.usage.View().Images["A"]; !got.Equal(tc.want) {
				t.Errorf("image A dated %s, want %s", got, tc.want)
			}
		})
	}
}

func TestStartupRemovesLeftoverContainers(t *testing.T) {
	manager, fake, recorder, _ := newManager(t, nil)
	fake.snapshot.Containers = []inventory.Container{
		{ID: "Old", ImageID: "sha256:o", State: "running", Created: T0.Add(-time.Hour)},
		{ID: "New", ImageID: "sha256:n", State: "running", Created: T0.Add(10 * time.Second)},
	}

	startup(t, manager, usage.Meta{})

	wantRemovals(t, fake, "rm-container:Old force=true")
	if len(recorder.evicted) == 0 {
		t.Fatal("no eviction reported")
	}
	got := recorder.evicted[0]
	if got.Kind != "container" || got.ID != "Old" || got.Reason != report.Leftover {
		t.Errorf("evicted[0] = %+v, want container Old, reason %q", got, report.Leftover)
	}
}

func TestStartupDeletesOldCleanerFiles(t *testing.T) {
	manager, _, _, _ := newManager(t, nil)
	dir := manager.statDir
	if err := os.Mkdir(filepath.Join(dir, "events"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"events/1700000000", "last_cleaned_ts", "last_cleaned_pod", "last_pruned_ts", "last_pruned_pod",
		"cleaner_agent_actions_images", "created", "last_used", "pods",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	startup(t, manager, usage.Meta{})

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{"created", "last_used", "pods"}; !slices.Equal(names, want) {
		t.Errorf("stat dir holds %q, want %q", names, want)
	}
}

func TestStartupDryRunKeepsOldCleanerFiles(t *testing.T) {
	manager, _, _, _ := newManager(t, func(options *Options) { options.Config.IsDryRun = true })
	dir := manager.statDir
	if err := os.Mkdir(filepath.Join(dir, "events"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := []string{"cleaner_agent_actions_images", "events", "last_cleaned_ts"}
	for _, name := range []string{"events/1700000000", "last_cleaned_ts", "cleaner_agent_actions_images"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	startup(t, manager, usage.Meta{})

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, want) {
		t.Errorf("stat dir holds %q, want %q", names, want)
	}
}

func TestStartupReportsSummary(t *testing.T) {
	manager, fake, recorder, _ := newManager(t, nil)
	fake.snapshot = inventory.Snapshot{
		Images:  []inventory.Image{{ID: "A"}, {ID: "B"}},
		Volumes: []inventory.Volume{{Name: "v"}},
		BuildCache: []inventory.CacheRecord{
			{ID: "r1", Type: "regular", Size: 10},
			{ID: "r2", Type: "regular", Size: 20},
		},
	}

	startup(t, manager, usage.Meta{IsFound: true, Age: 90 * time.Second})

	if len(recorder.started) != 1 {
		t.Fatalf("started reported %d times, want 1", len(recorder.started))
	}
	want := report.StartSummary{
		Disk:       fake.disk.stat,
		Thresholds: manager.thresholds,
		Images:     2, Volumes: 1, BuildCacheRecords: 2, BuildCacheBytes: 30,
		HasState: true, StateAge: 90 * time.Second,
	}
	if got := recorder.started[0]; got != want {
		t.Errorf("started[0] = %+v, want %+v", got, want)
	}
}

func TestStartupFailsWhenDockerIsDown(t *testing.T) {
	manager, fake, recorder, _ := newManager(t, nil)
	fake.snapErr = errors.New("daemon unavailable")

	err := manager.Startup(context.Background(), usage.Meta{})

	if !errors.Is(err, fake.snapErr) {
		t.Errorf("Startup returned %v, want %v", err, fake.snapErr)
	}
	if len(recorder.started) != 0 {
		t.Errorf("started = %+v, want none", recorder.started)
	}
}

func TestAgeSweep(t *testing.T) {
	sweeping := func(options *Options) {
		options.Config.MaxUnusedAge = 72 * time.Hour
		options.Config.AgeSweepInterval = time.Hour
	}

	t.Run("startup and interval", func(t *testing.T) {
		manager, fake, recorder, clock := newManager(t, sweeping)
		fake.disk.stat.FreeBytes = 900
		addImage(manager, fake, "A", T0.Add(-80*time.Hour), 10)
		addImage(manager, fake, "B", T0.Add(-10*time.Hour), 10)

		startup(t, manager, usage.Meta{})

		wantRemovals(t, fake, "rm-image:A")
		if got := recorder.evicted[0]; got.Reason != report.AgeLimit {
			t.Errorf("evicted[0] reason %q, want %q", got.Reason, report.AgeLimit)
		}

		addImage(manager, fake, "C", T0.Add(-80*time.Hour), 10)
		tick(manager, clock, 59*60)
		wantRemovals(t, fake, "rm-image:A")
		tick(manager, clock, 60*60)
		wantRemovals(t, fake, "rm-image:A", "rm-image:C")
	})

	t.Run("a sweep that cannot list is tried again on the next tick", func(t *testing.T) {
		manager, fake, _, clock := newManager(t, sweeping)
		fake.disk.stat.FreeBytes = 900
		addImage(manager, fake, "A", T0.Add(-90*time.Hour), 10)
		fake.snapErr = errors.New("docker is down")

		tick(manager, clock, 0)
		wantRemovals(t, fake)

		fake.snapErr = nil
		tick(manager, clock, 1)
		wantRemovals(t, fake, "rm-image:A")
		before := count(fake.calls, "snapshot")
		tick(manager, clock, 2)
		if n := count(fake.calls, "snapshot") - before; n != 0 {
			t.Errorf("%d snapshots one second after a sweep that succeeded, want none until the interval has passed", n)
		}
	})

	t.Run("off", func(t *testing.T) {
		manager, fake, _, clock := newManager(t, func(options *Options) { options.Config.AgeSweepInterval = time.Hour })
		fake.disk.stat.FreeBytes = 900
		addImage(manager, fake, "A", T0.Add(-80*time.Hour), 10)
		addImage(manager, fake, "B", T0.Add(-10*time.Hour), 10)

		startup(t, manager, usage.Meta{})
		for _, second := range []int{0, 60 * 60, 120 * 60} {
			tick(manager, clock, second)
		}

		wantRemovals(t, fake)
	})

	t.Run("prune deletes nothing with an advancing clock", func(t *testing.T) {
		manager, fake, _, clock := newManager(t, sweeping)
		clock.step = time.Second
		fake.disk.stat.FreeBytes = 900
		fake.isPruneNoop = true
		fake.snapshot.BuildCache = []inventory.CacheRecord{
			{ID: "r", Type: "regular", Size: 300, Created: T0.Add(-80 * time.Hour), LastUsed: T0.Add(-80 * time.Hour)},
		}

		if err := manager.Startup(endedAfter(t, fake, 10), usage.Meta{}); err != nil {
			t.Fatalf("Startup: %v", err)
		}

		var prunes []string
		for _, call := range fake.calls {
			if strings.HasPrefix(call, "prune ") {
				prunes = append(prunes, call)
			}
		}
		if len(prunes) != 1 || !strings.HasSuffix(prunes[0], " all=false max=0") {
			t.Errorf("prunes = %q, want exactly one, with all=false max=0", prunes)
		}
	})

	t.Run("dry run lists the queue from one snapshot", func(t *testing.T) {
		manager, fake, recorder, clock := newManager(t, func(options *Options) {
			sweeping(options)
			options.Config.IsDryRun = true
		})
		fake.disk.stat.FreeBytes = 900
		addImage(manager, fake, "A", T0.Add(-90*time.Hour), 10)
		addImage(manager, fake, "B", T0.Add(-80*time.Hour), 10)

		manager.sweep(context.Background(), clock.now())

		wantRemovals(t, fake)
		if len(recorder.evicted) != 2 || !recorder.evicted[0].IsDryRun || !recorder.evicted[1].IsDryRun {
			t.Errorf("evicted = %+v, want A and B as dry runs", recorder.evicted)
		}
		if n := count(fake.calls, "snapshot"); n != 1 {
			t.Errorf("the dry-run sweep took %d snapshots, want 1", n)
		}
	})

	t.Run("termination", func(t *testing.T) {
		manager, fake, _, _ := newManager(t, sweeping)
		fake.disk.stat.FreeBytes = 900
		addImage(manager, fake, "A", T0.Add(-90*time.Hour), 10)
		addImage(manager, fake, "B", T0.Add(-80*time.Hour), 10)

		if err := manager.Startup(endedAfter(t, fake, 0), usage.Meta{}); err != nil {
			t.Fatalf("Startup: %v", err)
		}

		wantRemovals(t, fake, "rm-image:A")
	})
}

func TestStateWrittenAtMostOncePerInterval(t *testing.T) {
	t.Run("interval", func(t *testing.T) {
		manager, _, _, clock := newManager(t, func(options *Options) { options.Config.StateWriteInterval = 10 * time.Second })

		// Each write replaces the file through a rename, so a new file means a write.
		var prev os.FileInfo
		writes := 0
		var touched time.Time
		for second := 0; second < 25; second++ {
			touched = T0.Add(time.Minute + time.Duration(second)*time.Second)
			manager.usage.TouchImage("A", touched)
			tick(manager, clock, second)
			info, err := os.Stat(manager.statePath)
			if err != nil {
				continue
			}
			if prev == nil || !os.SameFile(prev, info) || !info.ModTime().Equal(prev.ModTime()) {
				writes++
			}
			prev = info
		}
		if writes > 3 {
			t.Errorf("state file written %d times in 25 seconds, want at most 3", writes)
		}

		tick(manager, clock, 30)
		usageLog, _, err := usage.Load(manager.statePath, clock.t)
		if err != nil {
			t.Fatal(err)
		}
		if got := usageLog.View().Images["A"]; !got.Equal(touched) {
			t.Errorf("state file has image A at %s, want the latest touch %s", got, touched)
		}
	})

	t.Run("failed write is retried after the interval", func(t *testing.T) {
		manager, _, _, clock := newManager(t, func(options *Options) { options.Config.StateWriteInterval = 10 * time.Second })
		blocker := filepath.Join(manager.statDir, "blocker")
		if err := os.WriteFile(blocker, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		manager.statePath = filepath.Join(blocker, "state.json")
		manager.usage.TouchImage("A", T0)

		tick(manager, clock, 0)

		manager.statePath = filepath.Join(manager.statDir, "cleaner", "state.json")
		tick(manager, clock, 5)
		if _, err := os.Stat(manager.statePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("state file written 5s after a failed write (stat error %v), want it retried only after 10s", err)
		}
		tick(manager, clock, 10)
		if _, err := os.Stat(manager.statePath); err != nil {
			t.Errorf("state file not written 10s after a failed write: %v", err)
		}
	})
}

func TestShutdown(t *testing.T) {
	manager, fake, recorder, clock := newManager(t, func(options *Options) { options.Config.KeepImages = config.Patterns{"keep:*"} })
	fake.disk.stat.FreeBytes = 150
	addImage(manager, fake, "A", at(-50), 60)
	tick(manager, clock, 0)
	if len(recorder.evicted) != 1 || recorder.evicted[0].FreedBytes != 60 {
		t.Fatalf("evicted = %+v, want one eviction of 60 bytes", recorder.evicted)
	}
	if err := os.Remove(manager.statePath); err != nil {
		t.Fatal(err)
	}
	fake.calls = nil

	label := map[string]string{"io.codefresh.operationName": "Exporting volume data"}
	fake.snapshot.Images = append(fake.snapshot.Images,
		inventory.Image{ID: "T", Labels: label},
		inventory.Image{ID: "K", Tags: []string{"keep:1"}, Labels: label},
	)
	fake.snapshot.Containers = []inventory.Container{
		{ID: "C1", ImageID: "sha256:c1", State: "running", Created: at(0.5)},
		{ID: "C2", ImageID: "sha256:c2", State: "exited", Created: at(0.5)},
	}
	stateBeforeRemoval := false
	fake.onRemove = func() {
		if len(destructive(fake)) == 1 {
			_, err := os.Stat(manager.statePath)
			stateBeforeRemoval = err == nil
		}
	}

	manager.Shutdown(context.Background())

	if !stateBeforeRemoval {
		t.Error("state file not written before the first removal")
	}
	if first := slices.IndexFunc(fake.calls, func(call string) bool { return strings.HasPrefix(call, "rm-") }); first < 0 || !slices.Equal(fake.calls[:first], []string{"containers"}) {
		t.Errorf("calls = %q, want only the container listing before the first removal", fake.calls)
	}
	wantRemovals(t, fake,
		"rm-container:C1 force=true", "rm-container:C2 force=true",
		"images-by-label:"+exportingLabel, "rm-image:T", "prune-networks")
	if len(recorder.finished) != 1 {
		t.Fatalf("finished reported %d times, want 1", len(recorder.finished))
	}
	got := recorder.finished[0]
	if want := (report.Totals{Count: 1, FreedBytes: 60}); got.Tiers[report.TierNormal] != want {
		t.Errorf("finished[0].Tiers[TierNormal] = %+v, want %+v", got.Tiers[report.TierNormal], want)
	}
	if got.FreeBytes != fake.disk.stat.FreeBytes {
		t.Errorf("finished[0].FreeBytes = %d, want %d", got.FreeBytes, fake.disk.stat.FreeBytes)
	}
	if got.ContainersRemoved != 2 || got.ExportImagesRemoved != 1 {
		t.Errorf("finished[0] removed %d containers and %d export images, want 2 and 1", got.ContainersRemoved, got.ExportImagesRemoved)
	}
}

func TestShutdownCountsOnlySuccessfulRemovals(t *testing.T) {
	manager, fake, recorder := lifecycleShutdownSetup(t, nil)
	fake.snapshot.Containers = append(fake.snapshot.Containers, inventory.Container{ID: "C2", ImageID: "sha256:c2", State: "exited", Created: at(0.5)})
	fake.snapshot.Images = append(fake.snapshot.Images, inventory.Image{ID: "T2", Labels: map[string]string{"io.codefresh.operationName": "Exporting volume data"}})
	fake.fail["container:C1"] = errors.New("conflict")
	fake.fail["image:T2"] = errors.New("conflict")

	manager.Shutdown(context.Background())

	if len(recorder.finished) != 1 {
		t.Fatalf("finished reported %d times, want 1", len(recorder.finished))
	}
	if got := recorder.finished[0]; got.ContainersRemoved != 1 || got.ExportImagesRemoved != 1 {
		t.Errorf("finished[0] removed %d containers and %d export images, want 1 and 1", got.ContainersRemoved, got.ExportImagesRemoved)
	}
}

func TestContainerRemovalKeepsPinnedVolumes(t *testing.T) {
	manager, fake, _, _ := newManager(t, func(options *Options) { options.Config.KeepVolumes = config.Patterns{"keep-*"} })
	fake.snapshot.Containers = []inventory.Container{
		{ID: "Old", ImageID: "sha256:o", State: "exited", Created: T0.Add(-time.Hour), Volumes: []string{"keep-data"}},
	}

	startup(t, manager, usage.Meta{})

	wantRemovals(t, fake, "rm-container:Old force=true keep-volumes")

	fake.calls = nil
	fake.snapshot.Containers = []inventory.Container{
		{ID: "C1", ImageID: "sha256:c1", State: "running", Created: at(0.5), Volumes: []string{"keep-data"}},
	}

	manager.Shutdown(context.Background())

	if got := destructive(fake); len(got) == 0 || got[0] != "rm-container:C1 force=true keep-volumes" {
		t.Errorf("removals = %q, want first %q", got, "rm-container:C1 force=true keep-volumes")
	}
}

func lifecycleShutdownSetup(t *testing.T, mutate func(*Options)) (*Manager, *fakeDocker, *recorder) {
	t.Helper()
	manager, fake, recorder, _ := newManager(t, mutate)
	fake.snapshot.Images = []inventory.Image{
		{ID: "T", Labels: map[string]string{"io.codefresh.operationName": "Exporting volume data"}},
	}
	fake.snapshot.Containers = []inventory.Container{{ID: "C1", ImageID: "sha256:c1", State: "running", Created: at(0.5)}}
	return manager, fake, recorder
}

func TestShutdownStopsAtDeadline(t *testing.T) {
	manager, fake, recorder := lifecycleShutdownSetup(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	manager.Shutdown(ctx)

	if got := destructive(fake); len(got) != 0 {
		t.Errorf("removals = %q, want none", got)
	}
	if _, err := os.Stat(manager.statePath); err != nil {
		t.Errorf("state file not written: %v", err)
	}
	if len(recorder.finished) != 1 {
		t.Errorf("finished reported %d times, want 1", len(recorder.finished))
	}
}

func TestShutdownDryRun(t *testing.T) {
	manager, fake, recorder := lifecycleShutdownSetup(t, func(options *Options) { options.Config.IsDryRun = true })

	manager.Shutdown(context.Background())

	if got := destructive(fake); len(got) != 0 {
		t.Errorf("removals = %q, want none", got)
	}
	if len(recorder.finished) != 1 {
		t.Fatalf("finished reported %d times, want 1", len(recorder.finished))
	}
	if got := recorder.finished[0]; got.ContainersRemoved != 0 || got.ExportImagesRemoved != 0 {
		t.Errorf("dry run reports %d containers and %d export images removed, want 0", got.ContainersRemoved, got.ExportImagesRemoved)
	}
}
