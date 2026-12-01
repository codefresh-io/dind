package manager

import (
	"context"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/inventory"
	"github.com/codefresh-io/dind-cleaner/internal/policy"
	"github.com/codefresh-io/dind-cleaner/internal/report"
)

// sweep evicts tier-1 candidates unused for longer than Config.MaxUnusedAge,
// whatever the free space. Like a pass it takes a new snapshot before every
// removal. It uses now for every age check: the build-cache candidate's key
// includes its bound, so one reading keeps a skipped prune skipped.
func (manager *Manager) sweep(ctx context.Context, now time.Time) {
	skipped := map[policy.Key]bool{}
	var snapshot *inventory.Snapshot
	for ctx.Err() == nil {
		var err error
		if snapshot, err = manager.snapshot(ctx, snapshot); err != nil {
			manager.logger.Error("cannot list Docker objects", "error", err)
			return
		}
		// The interval counts only from a sweep that could list Docker's
		// objects; one that could not is tried again on the next tick.
		manager.lastSweep = now
		candidate, ok := first(policy.Expired(manager.input(*snapshot), now, manager.config.MaxUnusedAge), skipped)
		if !ok {
			return
		}
		if err := manager.evict(ctx, candidate, report.AgeLimit, skipped); err != nil {
			return
		}
	}
}
