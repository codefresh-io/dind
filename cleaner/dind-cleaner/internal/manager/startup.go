package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
func (manager *Manager) Startup(ctx context.Context, meta usage.Meta) error {
	snap, err := manager.docker.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("list Docker objects: %w", err)
	}
	// After a restart inside the same pod, items with no entry may belong to
	// the running build; otherwise they are cache from before it.
	unknownAt := manager.podStart.Add(-time.Second)
	if meta.SamePod(manager.podStart) {
		unknownAt = manager.now()
	}
	manager.usage.Reconcile(snap, unknownAt)

	manager.removeLeftovers(ctx, snap)
	manager.deleteOldCleanerFiles()
	if manager.config.MaxUnusedAge > 0 {
		manager.sweep(ctx, manager.now())
	}
	manager.reportStart(ctx, snap, meta)
	return nil
}

func (manager *Manager) removeLeftovers(ctx context.Context, snap inventory.Snapshot) {
	skipped := map[string]bool{}
	for _, c := range snap.Containers {
		if !c.Created.Before(manager.podStart) {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		cand := policy.Candidate{Kind: policy.Container, ID: c.ID, LastUsed: c.Created}
		if err := manager.evict(ctx, cand, 0, report.Leftover, snap, policy.Pressure{}, skipped); err != nil {
			manager.logger.Error("cannot read free space", "error", err)
			return
		}
	}
}

func (manager *Manager) deleteOldCleanerFiles() {
	entries, err := os.ReadDir(manager.statDir)
	if err != nil && !os.IsNotExist(err) {
		manager.logger.Error("cannot list the stat directory", "path", manager.statDir, "error", err)
	}
	for _, e := range entries {
		if !slices.Contains(oldCleanerFiles, e.Name()) && !strings.HasPrefix(e.Name(), oldCleanerActionsPrefix) {
			continue
		}
		path := filepath.Join(manager.statDir, e.Name())
		if manager.config.DryRun {
			manager.logger.Info("would delete the old cleaner's file", "path", path)
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			manager.logger.Error("cannot delete the old cleaner's file", "path", path, "error", err)
		}
	}
}

// reportStart reports the start summary from a new snapshot, or from fallback
// when Docker cannot be listed.
func (manager *Manager) reportStart(ctx context.Context, fallback inventory.Snapshot, meta usage.Meta) {
	snap, err := manager.docker.Snapshot(ctx)
	if err != nil {
		manager.logger.Error("cannot list Docker objects for the start summary; using the startup listing", "error", err)
		snap = fallback
	}
	stat, err := manager.readDisk()
	if err != nil {
		manager.logger.Error("cannot read free space", "error", err)
	}
	var cacheBytes int64
	for _, r := range snap.BuildCache {
		cacheBytes += r.Size
	}
	manager.reporter.Started(report.StartSummary{
		Disk:              stat,
		Levels:            manager.thresholds,
		Images:            len(snap.Images),
		Volumes:           len(snap.Volumes),
		BuildCacheRecords: len(snap.BuildCache),
		BuildCacheBytes:   cacheBytes,
		StateFound:        meta.Found,
		StateAge:          meta.Age,
	})
}
