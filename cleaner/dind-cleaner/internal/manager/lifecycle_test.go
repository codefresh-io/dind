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

func startup(t *testing.T, m *Manager, meta usage.Meta) {
	t.Helper()
	if err := m.Startup(context.Background(), meta); err != nil {
		t.Fatalf("Startup: %v", err)
	}
}

// destructive returns the calls that remove something.
func destructive(f *fakeDocker) []string {
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "rm-") || strings.HasPrefix(c, "prune") {
			out = append(out, c)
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
		{"restart in the same pod", usage.Meta{Found: true, PodStart: T0}, T0.Add(time.Minute)},
		{"state from an earlier pod", usage.Meta{Found: true, PodStart: T0.Add(-time.Hour)}, T0.Add(-time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f, _, _ := newManager(t, nil)
			f.snap.Images = []inventory.Image{{ID: "A", Created: T0.Add(-time.Hour)}}

			startup(t, m, tc.meta)

			if got := m.d.Usage.View().Images["A"]; !got.Equal(tc.want) {
				t.Errorf("image A dated %s, want %s", got, tc.want)
			}
		})
	}
}

func TestStartupRemovesLeftoverContainers(t *testing.T) {
	m, f, rec, _ := newManager(t, nil)
	f.snap.Containers = []inventory.Container{
		{ID: "Old", ImageID: "sha256:o", State: "running", Created: T0.Add(-time.Hour)},
		{ID: "New", ImageID: "sha256:n", State: "running", Created: T0.Add(10 * time.Second)},
	}

	startup(t, m, usage.Meta{})

	wantRemovals(t, f, "rm-container:Old force=true")
	if len(rec.evicted) == 0 {
		t.Fatal("no eviction reported")
	}
	got := rec.evicted[0]
	if got.Kind != "container" || got.ID != "Old" || got.Tier != 0 || got.Reason != report.Leftover {
		t.Errorf("evicted[0] = %+v, want container Old, tier 0, reason %q", got, report.Leftover)
	}
}

func TestStartupDeletesOldCleanerFiles(t *testing.T) {
	m, _, _, _ := newManager(t, nil)
	dir := m.o.StatDir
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

	startup(t, m, usage.Meta{})

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"created", "last_used", "pods"}; !slices.Equal(names, want) {
		t.Errorf("stat dir holds %q, want %q", names, want)
	}
}

func TestStartupDryRunKeepsOldCleanerFiles(t *testing.T) {
	m, _, _, _ := newManager(t, func(o *Options) { o.Config.DryRun = true })
	dir := m.o.StatDir
	if err := os.Mkdir(filepath.Join(dir, "events"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := []string{"cleaner_agent_actions_images", "events", "last_cleaned_ts"}
	for _, name := range []string{"events/1700000000", "last_cleaned_ts", "cleaner_agent_actions_images"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	startup(t, m, usage.Meta{})

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, want) {
		t.Errorf("stat dir holds %q, want %q", names, want)
	}
}

func TestStartupReportsSummary(t *testing.T) {
	m, f, rec, _ := newManager(t, nil)
	f.snap = inventory.Snapshot{
		Images:  []inventory.Image{{ID: "A"}, {ID: "B"}},
		Volumes: []inventory.Volume{{Name: "v"}},
		BuildCache: []inventory.CacheRecord{
			{ID: "r1", Type: "regular", Size: 10},
			{ID: "r2", Type: "regular", Size: 20},
		},
	}

	startup(t, m, usage.Meta{Found: true, Age: 90 * time.Second})

	if len(rec.started) != 1 {
		t.Fatalf("started reported %d times, want 1", len(rec.started))
	}
	want := report.StartSummary{
		Disk:   f.disk.stat,
		Levels: m.o.Thresholds,
		Images: 2, Volumes: 1, BuildCacheRecords: 2, BuildCacheBytes: 30,
		StateFound: true, StateAge: 90 * time.Second,
	}
	if got := rec.started[0]; got != want {
		t.Errorf("started[0] = %+v, want %+v", got, want)
	}
}

func TestStartupFailsWhenDockerIsDown(t *testing.T) {
	m, f, rec, _ := newManager(t, nil)
	f.snapErr = errors.New("daemon unavailable")

	err := m.Startup(context.Background(), usage.Meta{})

	if !errors.Is(err, f.snapErr) {
		t.Errorf("Startup returned %v, want %v", err, f.snapErr)
	}
	if len(rec.started) != 0 {
		t.Errorf("started = %+v, want none", rec.started)
	}
}

func TestAgeSweep(t *testing.T) {
	sweeping := func(o *Options) {
		o.Config.MaxUnusedAge = 72 * time.Hour
		o.Config.AgeSweepInterval = time.Hour
	}

	t.Run("startup and interval", func(t *testing.T) {
		m, f, rec, clk := newManager(t, sweeping)
		f.disk.stat.FreeBytes = 900
		addImage(m, f, "A", T0.Add(-80*time.Hour), 10)
		addImage(m, f, "B", T0.Add(-10*time.Hour), 10)

		startup(t, m, usage.Meta{})

		wantRemovals(t, f, "rm-image:A")
		if got := rec.evicted[0]; got.Reason != report.AgeLimit || got.Tier != 1 {
			t.Errorf("evicted[0] tier %d reason %q, want tier 1 reason %q", got.Tier, got.Reason, report.AgeLimit)
		}

		addImage(m, f, "C", T0.Add(-80*time.Hour), 10)
		tick(m, clk, 59*60)
		wantRemovals(t, f, "rm-image:A")
		tick(m, clk, 60*60)
		wantRemovals(t, f, "rm-image:A", "rm-image:C")
	})

	t.Run("a sweep that cannot list is tried again on the next tick", func(t *testing.T) {
		m, f, _, clk := newManager(t, sweeping)
		f.disk.stat.FreeBytes = 900
		addImage(m, f, "A", T0.Add(-90*time.Hour), 10)
		f.snapErr = errors.New("docker is down")

		tick(m, clk, 0)
		wantRemovals(t, f)

		f.snapErr = nil
		tick(m, clk, 1)
		wantRemovals(t, f, "rm-image:A")
		before := count(f.calls, "snapshot")
		tick(m, clk, 2)
		if n := count(f.calls, "snapshot") - before; n != 0 {
			t.Errorf("%d snapshots one second after a sweep that succeeded, want none until the interval has passed", n)
		}
	})

	t.Run("off", func(t *testing.T) {
		m, f, _, clk := newManager(t, func(o *Options) { o.Config.AgeSweepInterval = time.Hour })
		f.disk.stat.FreeBytes = 900
		addImage(m, f, "A", T0.Add(-80*time.Hour), 10)
		addImage(m, f, "B", T0.Add(-10*time.Hour), 10)

		startup(t, m, usage.Meta{})
		for _, s := range []int{0, 60 * 60, 120 * 60} {
			tick(m, clk, s)
		}

		wantRemovals(t, f)
	})

	t.Run("prune deletes nothing with an advancing clock", func(t *testing.T) {
		m, f, _, clk := newManager(t, sweeping)
		clk.step = time.Second
		f.disk.stat.FreeBytes = 900
		f.pruneNoop = true
		f.snap.BuildCache = []inventory.CacheRecord{
			{ID: "r", Type: "regular", Size: 300, Created: T0.Add(-80 * time.Hour), LastUsed: T0.Add(-80 * time.Hour)},
		}

		if err := m.Startup(endedAfter(t, f, 10), usage.Meta{}); err != nil {
			t.Fatalf("Startup: %v", err)
		}

		var prunes []string
		for _, c := range f.calls {
			if strings.HasPrefix(c, "prune ") {
				prunes = append(prunes, c)
			}
		}
		if len(prunes) != 1 || !strings.HasSuffix(prunes[0], " all=false max=0") {
			t.Errorf("prunes = %q, want exactly one, with all=false max=0", prunes)
		}
	})

	t.Run("dry run lists the queue from one snapshot", func(t *testing.T) {
		m, f, rec, clk := newManager(t, func(o *Options) {
			sweeping(o)
			o.Config.DryRun = true
		})
		f.disk.stat.FreeBytes = 900
		addImage(m, f, "A", T0.Add(-90*time.Hour), 10)
		addImage(m, f, "B", T0.Add(-80*time.Hour), 10)

		m.sweep(context.Background(), clk.now())

		wantRemovals(t, f)
		if len(rec.evicted) != 2 || !rec.evicted[0].DryRun || !rec.evicted[1].DryRun {
			t.Errorf("evicted = %+v, want A and B as dry runs", rec.evicted)
		}
		if n := count(f.calls, "snapshot"); n != 1 {
			t.Errorf("the dry-run sweep took %d snapshots, want 1", n)
		}
	})

	t.Run("termination", func(t *testing.T) {
		m, f, _, _ := newManager(t, sweeping)
		f.disk.stat.FreeBytes = 900
		addImage(m, f, "A", T0.Add(-90*time.Hour), 10)
		addImage(m, f, "B", T0.Add(-80*time.Hour), 10)

		if err := m.Startup(endedAfter(t, f, 0), usage.Meta{}); err != nil {
			t.Fatalf("Startup: %v", err)
		}

		wantRemovals(t, f, "rm-image:A")
	})
}

func TestStateWrittenAtMostOncePerInterval(t *testing.T) {
	t.Run("interval", func(t *testing.T) {
		m, _, _, clk := newManager(t, func(o *Options) { o.Config.StateWriteInterval = 10 * time.Second })

		// Each write replaces the file through a rename, so a new file means a write.
		var prev os.FileInfo
		writes := 0
		var touched time.Time
		for s := 0; s < 25; s++ {
			touched = T0.Add(time.Minute + time.Duration(s)*time.Second)
			m.d.Usage.TouchImage("A", touched)
			tick(m, clk, s)
			info, err := os.Stat(m.o.StatePath)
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

		tick(m, clk, 30)
		l, _, err := usage.Load(m.o.StatePath, clk.t)
		if err != nil {
			t.Fatal(err)
		}
		if got := l.View().Images["A"]; !got.Equal(touched) {
			t.Errorf("state file has image A at %s, want the latest touch %s", got, touched)
		}
	})

	t.Run("failed write is retried after the interval", func(t *testing.T) {
		m, _, _, clk := newManager(t, func(o *Options) { o.Config.StateWriteInterval = 10 * time.Second })
		blocker := filepath.Join(m.o.StatDir, "blocker")
		if err := os.WriteFile(blocker, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		m.o.StatePath = filepath.Join(blocker, "state.json")
		m.d.Usage.TouchImage("A", T0)

		tick(m, clk, 0)

		m.o.StatePath = filepath.Join(m.o.StatDir, "cleaner", "state.json")
		tick(m, clk, 5)
		if _, err := os.Stat(m.o.StatePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("state file written 5s after a failed write (stat error %v), want it retried only after 10s", err)
		}
		tick(m, clk, 10)
		if _, err := os.Stat(m.o.StatePath); err != nil {
			t.Errorf("state file not written 10s after a failed write: %v", err)
		}
	})
}

func TestShutdown(t *testing.T) {
	m, f, rec, clk := newManager(t, func(o *Options) { o.Config.KeepImages = config.Patterns{"keep:*"} })
	f.disk.stat.FreeBytes = 150
	addImage(m, f, "A", at(-50), 60)
	tick(m, clk, 0)
	if len(rec.evicted) != 1 || rec.evicted[0].FreedBytes != 60 {
		t.Fatalf("evicted = %+v, want one eviction of 60 bytes", rec.evicted)
	}
	if err := os.Remove(m.o.StatePath); err != nil {
		t.Fatal(err)
	}
	f.calls = nil

	label := map[string]string{"io.codefresh.operationName": "Exporting volume data"}
	f.snap.Images = append(f.snap.Images,
		inventory.Image{ID: "T", Labels: label},
		inventory.Image{ID: "K", Tags: []string{"keep:1"}, Labels: label},
	)
	f.snap.Containers = []inventory.Container{
		{ID: "C1", ImageID: "sha256:c1", State: "running", Created: at(0.5)},
		{ID: "C2", ImageID: "sha256:c2", State: "exited", Created: at(0.5)},
	}
	stateBeforeRemoval := false
	f.onRemove = func() {
		if len(destructive(f)) == 1 {
			_, err := os.Stat(m.o.StatePath)
			stateBeforeRemoval = err == nil
		}
	}

	m.Shutdown(context.Background())

	if !stateBeforeRemoval {
		t.Error("state file not written before the first removal")
	}
	if first := slices.IndexFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "rm-") }); first < 0 || !slices.Equal(f.calls[:first], []string{"containers"}) {
		t.Errorf("calls = %q, want only the container listing before the first removal", f.calls)
	}
	wantRemovals(t, f,
		"rm-container:C1 force=true", "rm-container:C2 force=true",
		"images-by-label:"+exportingLabel, "rm-image:T", "prune-networks")
	if len(rec.finished) != 1 {
		t.Fatalf("finished reported %d times, want 1", len(rec.finished))
	}
	got := rec.finished[0]
	if want := (report.Totals{Count: 1, FreedBytes: 60}); got.Tiers[1] != want {
		t.Errorf("finished[0].Tiers[1] = %+v, want %+v", got.Tiers[1], want)
	}
	if got.FreeBytes != f.disk.stat.FreeBytes {
		t.Errorf("finished[0].FreeBytes = %d, want %d", got.FreeBytes, f.disk.stat.FreeBytes)
	}
	if got.ContainersRemoved != 2 || got.ExportImagesRemoved != 1 {
		t.Errorf("finished[0] removed %d containers and %d export images, want 2 and 1", got.ContainersRemoved, got.ExportImagesRemoved)
	}
}

func TestShutdownCountsOnlySuccessfulRemovals(t *testing.T) {
	m, f, rec := lifecycleShutdownSetup(t, nil)
	f.snap.Containers = append(f.snap.Containers, inventory.Container{ID: "C2", ImageID: "sha256:c2", State: "exited", Created: at(0.5)})
	f.snap.Images = append(f.snap.Images, inventory.Image{ID: "T2", Labels: map[string]string{"io.codefresh.operationName": "Exporting volume data"}})
	f.fail["container:C1"] = errors.New("conflict")
	f.fail["image:T2"] = errors.New("conflict")

	m.Shutdown(context.Background())

	if len(rec.finished) != 1 {
		t.Fatalf("finished reported %d times, want 1", len(rec.finished))
	}
	if got := rec.finished[0]; got.ContainersRemoved != 1 || got.ExportImagesRemoved != 1 {
		t.Errorf("finished[0] removed %d containers and %d export images, want 1 and 1", got.ContainersRemoved, got.ExportImagesRemoved)
	}
}

func TestContainerRemovalKeepsPinnedVolumes(t *testing.T) {
	m, f, _, _ := newManager(t, func(o *Options) { o.Config.KeepVolumes = config.Patterns{"keep-*"} })
	f.snap.Containers = []inventory.Container{
		{ID: "Old", ImageID: "sha256:o", State: "exited", Created: T0.Add(-time.Hour), Volumes: []string{"keep-data"}},
	}

	startup(t, m, usage.Meta{})

	wantRemovals(t, f, "rm-container:Old force=true keep-volumes")

	f.calls = nil
	f.snap.Containers = []inventory.Container{
		{ID: "C1", ImageID: "sha256:c1", State: "running", Created: at(0.5), Volumes: []string{"keep-data"}},
	}

	m.Shutdown(context.Background())

	if got := destructive(f); len(got) == 0 || got[0] != "rm-container:C1 force=true keep-volumes" {
		t.Errorf("removals = %q, want first %q", got, "rm-container:C1 force=true keep-volumes")
	}
}

func lifecycleShutdownSetup(t *testing.T, mutate func(*Options)) (*Manager, *fakeDocker, *recorder) {
	t.Helper()
	m, f, rec, _ := newManager(t, mutate)
	f.snap.Images = []inventory.Image{
		{ID: "T", Labels: map[string]string{"io.codefresh.operationName": "Exporting volume data"}},
	}
	f.snap.Containers = []inventory.Container{{ID: "C1", ImageID: "sha256:c1", State: "running", Created: at(0.5)}}
	return m, f, rec
}

func TestShutdownStopsAtDeadline(t *testing.T) {
	m, f, rec := lifecycleShutdownSetup(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	m.Shutdown(ctx)

	if got := destructive(f); len(got) != 0 {
		t.Errorf("removals = %q, want none", got)
	}
	if _, err := os.Stat(m.o.StatePath); err != nil {
		t.Errorf("state file not written: %v", err)
	}
	if len(rec.finished) != 1 {
		t.Errorf("finished reported %d times, want 1", len(rec.finished))
	}
}

func TestShutdownDryRun(t *testing.T) {
	m, f, rec := lifecycleShutdownSetup(t, func(o *Options) { o.Config.DryRun = true })

	m.Shutdown(context.Background())

	if got := destructive(f); len(got) != 0 {
		t.Errorf("removals = %q, want none", got)
	}
	if len(rec.finished) != 1 {
		t.Fatalf("finished reported %d times, want 1", len(rec.finished))
	}
	if got := rec.finished[0]; got.ContainersRemoved != 0 || got.ExportImagesRemoved != 0 {
		t.Errorf("dry run reports %d containers and %d export images removed, want 0", got.ContainersRemoved, got.ExportImagesRemoved)
	}
}
