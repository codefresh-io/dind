package manager

import (
	"context"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/policy"
	"github.com/codefresh-io/dind-cleaner/internal/report"
)

// sweep evicts tier-1 candidates unused for longer than Config.MaxUnusedAge,
// whatever the free space. Like a pass it takes a new snapshot before every
// removal. It uses now for every age check: the build-cache candidate's key
// includes its bound, so one reading keeps a skipped prune skipped.
func (m *Manager) sweep(ctx context.Context, now time.Time) {
	m.lastSweep = now
	skipped := map[string]bool{}
	for !m.stopped.Load() && ctx.Err() == nil {
		snap, err := m.d.Docker.Snapshot(ctx)
		if err != nil {
			m.d.Logger.Error("cannot list Docker objects", "error", err)
			return
		}
		m.d.Usage.Reconcile(snap, m.d.Now())
		c, ok := first(policy.Expired(m.input(snap), now, m.o.Config.MaxUnusedAge), skipped)
		if !ok {
			return
		}
		// No pressure is passed, so a build-cache prune has no bound.
		if err := m.evict(ctx, c, 1, report.AgeLimit, snap, policy.Pressure{}, skipped); err != nil {
			m.d.Logger.Error("cannot read free space", "error", err)
			return
		}
	}
}
