package manager

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/disk"
	"github.com/codefresh-io/dind-cleaner/internal/docker"
	"github.com/codefresh-io/dind-cleaner/internal/inventory"
	"github.com/codefresh-io/dind-cleaner/internal/policy"
	"github.com/codefresh-io/dind-cleaner/internal/report"
)

type outcome int

const (
	met outcome = iota
	exhausted
	failed
	stopped
)

// errNothingPruned is a build-cache prune that deleted no record. It takes
// the batch out of the pass like a failed removal, but it is an ordinary
// outcome and is not logged as a failure.
var errNothingPruned = errors.New("build-cache prune deleted nothing")

type passResult struct {
	outcome  outcome
	stat     disk.Stat
	pressure policy.Pressure
	input    policy.Input
}

// pass evicts one candidate at a time until the target is met. It takes a new
// snapshot before every removal, so a container removal sends it back to the
// start of tier 2 and anything the running build has just started using drops
// out of the queue.
func (manager *Manager) pass(ctx context.Context) passResult {
	skipped := map[policy.Key]bool{}
	tier2 := false
	var snap *inventory.Snapshot
	// Tier 2's build-cache batch prunes up to this time and its key includes
	// it, so one reading for the whole pass keeps a skipped batch skipped.
	start := manager.now()
	var res passResult
	for {
		if ctx.Err() != nil {
			res.outcome = stopped
			return res
		}
		stat, err := manager.readDisk()
		if err != nil {
			manager.logger.Error("cannot read free space", "error", err)
			res.outcome = failed
			return res
		}
		p := policy.Assess(stat, manager.thresholds)
		res.stat, res.pressure = stat, p
		if !tier2 && p.MetTarget || tier2 && p.MetEmergencyTarget {
			res.outcome = met
			return res
		}
		if snap, err = manager.snapshot(ctx, snap); err != nil {
			manager.logger.Error("cannot list Docker objects", "error", err)
			res.outcome = failed
			return res
		}
		in := manager.input(*snap)
		res.input = in

		c, ok := first(policy.Tier1(in, p.PruneBytes), skipped)
		tier, reason := 1, report.BelowMinFree
		if !ok {
			if !tier2 {
				if !p.BelowEmergency {
					res.outcome = exhausted
					return res
				}
				tier2 = true
			}
			steps := policy.Tier2(in, start, p.EmergencyPruneBytes)
			if c, ok = first(slices.Concat(steps[:]...), skipped); !ok {
				res.outcome = exhausted
				return res
			}
			tier, reason = 2, report.Emergency
		}
		if err := manager.evict(ctx, c, tier, reason, skipped); err != nil {
			manager.logger.Error("cannot read free space", "error", err)
			res.outcome = failed
			return res
		}
	}
}

// snapshot returns a new listing of Docker's objects, reconciled with the
// usage log. Dry run removes nothing, so there the listing a pass or sweep
// already has still holds its whole queue, and current is returned as it is.
func (manager *Manager) snapshot(ctx context.Context, current *inventory.Snapshot) (*inventory.Snapshot, error) {
	if current != nil && manager.config.DryRun {
		return current, nil
	}
	snap, err := manager.docker.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	manager.usage.Reconcile(snap, manager.now())
	return &snap, nil
}

func (manager *Manager) input(snap inventory.Snapshot) policy.Input {
	return policy.Input{
		Snapshot:    snap,
		Usage:       manager.usage.View(),
		PodStart:    manager.podStart,
		KeepImages:  manager.config.KeepImages,
		KeepVolumes: manager.config.KeepVolumes,
	}
}

func first(cands []policy.Candidate, skipped map[policy.Key]bool) (policy.Candidate, bool) {
	for _, c := range cands {
		if !skipped[c.Key()] {
			return c, true
		}
	}
	return policy.Candidate{}, false
}

// evict removes c and reports it. Whatever it tries is skipped for the rest
// of the pass, so an object Docker reports removed but keeps listing cannot
// make the pass spin. The one exception is a build-cache batch whose prune
// deleted records. The returned error means free space could not be read.
func (manager *Manager) evict(ctx context.Context, c policy.Candidate, tier int, reason report.Reason, skipped map[policy.Key]bool) error {
	before, err := manager.readDisk()
	if err != nil {
		return err
	}
	e := report.Eviction{
		Kind:       string(c.Kind),
		ID:         evictionID(c),
		Tags:       c.Tags,
		LastUsed:   c.LastUsed,
		Tier:       tier,
		Reason:     reason,
		FreeBefore: before.FreeBytes,
		FreeAfter:  before.FreeBytes,
	}
	skipped[c.Key()] = true
	if manager.config.DryRun {
		e.DryRun = true
		manager.reporter.Evicted(e)
		return nil
	}
	if err := manager.remove(ctx, c); err != nil {
		if errors.Is(err, errNothingPruned) {
			manager.logger.Info("build-cache prune deleted nothing; skipping the batch for this pass", "id", e.ID)
		} else {
			manager.logger.Warn("eviction failed; skipping it for this pass", "kind", e.Kind, "id", e.ID, "error", err)
		}
		return nil
	}
	if c.Kind == policy.BuildCache {
		// A bounded prune can leave free space just short of the target, and
		// the next prune of the same batch must come before newer items. Each
		// such prune deletes a record, so the pass cannot spin on it.
		delete(skipped, c.Key())
	}
	if after, err := manager.readDisk(); err != nil {
		manager.logger.Error("cannot read free space after eviction", "kind", e.Kind, "id", e.ID, "error", err)
	} else {
		e.FreeAfter = after.FreeBytes
	}
	e.FreedBytes = e.FreeAfter - e.FreeBefore
	manager.reporter.Evicted(e)
	t := manager.totals[tier]
	t.Count++
	t.FreedBytes += e.FreedBytes
	manager.totals[tier] = t
	switch c.Kind {
	case policy.Image:
		manager.usage.DropImage(c.ID)
	case policy.Volume:
		manager.usage.DropVolume(c.ID)
	}
	return nil
}

func (manager *Manager) remove(ctx context.Context, c policy.Candidate) error {
	switch c.Kind {
	case policy.Image:
		return manager.docker.RemoveImage(ctx, c.ID)
	case policy.Volume:
		return manager.docker.RemoveVolume(ctx, c.ID)
	case policy.Container:
		return manager.removeContainer(ctx, c.ID, c.Volumes, c.IsForced)
	case policy.BuildCache:
		if c.Until.IsZero() {
			return errors.New("build-cache candidate has no until bound")
		}
		deleted, err := manager.docker.PruneBuildCache(ctx, docker.PruneOptions{
			Until:        c.Until,
			All:          c.All,
			MaxUsedBytes: c.MaxUsedBytes,
		})
		if err != nil {
			return err
		}
		if deleted == 0 {
			return errNothingPruned
		}
		return nil
	}
	return fmt.Errorf("unknown candidate kind %q", c.Kind)
}

func (manager *Manager) removeContainer(ctx context.Context, id string, volumes []string, force bool) error {
	// Pinned volumes are never evicted, so a container mounting one keeps
	// all its volumes; its unpinned anonymous ones become candidates later.
	removeVolumes := !manager.config.KeepVolumes.Match(volumes...)
	return manager.docker.RemoveContainer(ctx, id, force, removeVolumes)
}

func evictionID(c policy.Candidate) string {
	if c.Kind == policy.BuildCache {
		return "until " + c.Until.UTC().Format(time.RFC3339Nano)
	}
	return c.ID
}
