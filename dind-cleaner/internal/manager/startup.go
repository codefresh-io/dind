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
	snapshot, err := manager.docker.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("list Docker objects: %w", err)
	}
	// After a restart inside the same pod, items with no entry may belong to
	// the running build; otherwise they are cache from before it.
	unknownAt := manager.podStart.Add(-time.Second)
	if meta.IsSamePod(manager.podStart) {
		unknownAt = manager.now()
	}
	manager.usage.Reconcile(snapshot, unknownAt)

	manager.removeLeftovers(ctx, snapshot)
	manager.deleteOldCleanerFiles()
	if manager.config.MaxUnusedAge > 0 {
		manager.sweep(ctx, manager.now())
	}
	manager.reportStart(ctx, snapshot, meta)
	return nil
}

func (manager *Manager) removeLeftovers(ctx context.Context, snapshot inventory.Snapshot) {
	skipped := map[policy.Key]bool{}
	for _, leftover := range policy.Leftovers(manager.input(snapshot)) {
		if ctx.Err() != nil {
			return
		}
		if err := manager.evict(ctx, leftover, report.Leftover, skipped); err != nil {
			return
		}
	}
}

func (manager *Manager) deleteOldCleanerFiles() {
	entries, err := os.ReadDir(manager.statDir)
	if err != nil && !os.IsNotExist(err) {
		manager.logger.Error("cannot list the stat directory", "path", manager.statDir, "error", err)
	}
	for _, entry := range entries {
		if !slices.Contains(oldCleanerFiles, entry.Name()) && !strings.HasPrefix(entry.Name(), oldCleanerActionsPrefix) {
			continue
		}
		path := filepath.Join(manager.statDir, entry.Name())
		if manager.config.IsDryRun {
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
	snapshot, err := manager.docker.Snapshot(ctx)
	if err != nil {
		manager.logger.Error("cannot list Docker objects for the start summary; using the startup listing", "error", err)
		snapshot = fallback
	}
	stat, _ := manager.diskStat()
	var cacheBytes int64
	for _, record := range snapshot.BuildCache {
		cacheBytes += record.Size
	}
	manager.reporter.Started(report.StartSummary{
		Disk:              stat,
		Thresholds:        manager.thresholds,
		Images:            len(snapshot.Images),
		Volumes:           len(snapshot.Volumes),
		BuildCacheRecords: len(snapshot.BuildCache),
		BuildCacheBytes:   cacheBytes,
		HasState:          meta.IsFound,
		StateAge:          meta.Age,
	})
}
