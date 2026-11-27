package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/inventory"
	"github.com/codefresh-io/dind-cleaner/internal/policy"
	"github.com/codefresh-io/dind-cleaner/internal/report"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

var oldCleanerFiles = []string{"events", "last_cleaned_ts", "last_cleaned_pod", "last_pruned_ts", "last_pruned_pod"}

const oldCleanerActionsPrefix = "cleaner_agent_actions_"

// Startup runs the startup routine up to the start summary. meta describes
// the state file the usage log was loaded from. Only a failure to list Docker
// objects at the start is returned; later failures are logged.
func (m *Manager) Startup(ctx context.Context, meta usage.Meta) error {
	snap, err := m.d.Docker.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("list Docker objects: %w", err)
	}
	// After a restart inside the same pod, items with no entry may belong to
	// the running build; otherwise they are cache from before it.
	unknownAt := m.o.PodStart.Add(-time.Second)
	if meta.SamePod(m.o.PodStart) {
		unknownAt = m.d.Now()
	}
	m.d.Usage.Reconcile(snap, unknownAt)

	m.removeLeftovers(ctx, snap)
	m.deleteOldCleanerFiles()
	if m.o.Config.MaxUnusedAge > 0 {
		m.sweep(ctx, m.d.Now())
	}
	m.reportStart(ctx, snap, meta)
	return nil
}

// removeLeftovers removes the containers an unclean shutdown of an earlier
// pod left behind.
func (m *Manager) removeLeftovers(ctx context.Context, snap inventory.Snapshot) {
	skipped := map[string]bool{}
	for _, c := range snap.Containers {
		if !c.Created.Before(m.o.PodStart) {
			continue
		}
		if m.stopped.Load() || ctx.Err() != nil {
			return
		}
		cand := policy.Candidate{Kind: policy.Container, ID: c.ID, LastUsed: c.Created}
		if err := m.evict(ctx, cand, 0, report.Leftover, snap, policy.Pressure{}, skipped); err != nil {
			m.d.Logger.Error("cannot read free space", "error", err)
			return
		}
	}
}

func (m *Manager) deleteOldCleanerFiles() {
	var paths []string
	for _, name := range oldCleanerFiles {
		paths = append(paths, filepath.Join(m.o.StatDir, name))
	}
	entries, err := os.ReadDir(m.o.StatDir)
	if err != nil && !os.IsNotExist(err) {
		m.d.Logger.Error("cannot list the stat directory", "path", m.o.StatDir, "error", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), oldCleanerActionsPrefix) {
			paths = append(paths, filepath.Join(m.o.StatDir, e.Name()))
		}
	}
	for _, p := range paths {
		if err := os.RemoveAll(p); err != nil {
			m.d.Logger.Error("cannot delete the old cleaner's file", "path", p, "error", err)
		}
	}
}

// reportStart reports the start summary from a new snapshot, or from fallback
// when Docker cannot be listed.
func (m *Manager) reportStart(ctx context.Context, fallback inventory.Snapshot, meta usage.Meta) {
	snap, err := m.d.Docker.Snapshot(ctx)
	if err != nil {
		m.d.Logger.Error("cannot list Docker objects for the start summary; using the startup listing", "error", err)
		snap = fallback
	}
	stat, err := m.d.Disk()
	if err != nil {
		m.d.Logger.Error("cannot read free space", "error", err)
	}
	var cacheBytes int64
	for _, r := range snap.BuildCache {
		cacheBytes += r.Size
	}
	m.d.Reporter.Started(report.StartSummary{
		Disk:              stat,
		Levels:            m.o.Thresholds,
		Images:            len(snap.Images),
		Volumes:           len(snap.Volumes),
		BuildCacheRecords: len(snap.BuildCache),
		BuildCacheBytes:   cacheBytes,
		StateFound:        meta.Found,
		StateAge:          meta.Age,
	})
}
