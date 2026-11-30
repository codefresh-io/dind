package manager

import (
	"context"
	"errors"
	"fmt"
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
	isEmergency := false
	var snapshot *inventory.Snapshot
	// Tier 2's build-cache batch prunes up to this time and its key includes
	// it, so one reading for the whole pass keeps a skipped batch skipped.
	start := manager.now()
	var result passResult
	for {
		if ctx.Err() != nil {
			result.outcome = stopped
			return result
		}
		stat, err := manager.diskStat()
		if err != nil {
			result.outcome = failed
			return result
		}
		pressure := policy.Assess(stat, manager.thresholds)
		result.stat, result.pressure = stat, pressure
		if !isEmergency && pressure.HasMetTarget || isEmergency && pressure.HasMetEmergencyTarget {
			result.outcome = met
			return result
		}
		if snapshot, err = manager.snapshot(ctx, snapshot); err != nil {
			manager.logger.Error("cannot list Docker objects", "error", err)
			result.outcome = failed
			return result
		}
		input := manager.input(*snapshot)
		result.input = input

		candidate, ok := first(policy.Tier1(input, pressure.PruneBytes), skipped)
		reason := report.BelowMinFree
		if !ok {
			if !isEmergency {
				if !pressure.IsBelowEmergency {
					result.outcome = exhausted
					return result
				}
				isEmergency = true
			}
			if candidate, ok = first(policy.Tier2(input, start, pressure.EmergencyPruneBytes), skipped); !ok {
				result.outcome = exhausted
				return result
			}
			reason = report.Emergency
		}
		if err := manager.evict(ctx, candidate, reason, skipped); err != nil {
			result.outcome = failed
			return result
		}
	}
}

// snapshot returns a new listing of Docker's objects, reconciled with the
// usage log. Dry run removes nothing, so there the listing a pass or sweep
// already has still holds its whole queue, and current is returned as it is.
func (manager *Manager) snapshot(ctx context.Context, current *inventory.Snapshot) (*inventory.Snapshot, error) {
	if current != nil && manager.config.IsDryRun {
		return current, nil
	}
	snapshot, err := manager.docker.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	manager.usage.Reconcile(snapshot, manager.now())
	return &snapshot, nil
}

func (manager *Manager) input(snapshot inventory.Snapshot) policy.Input {
	return policy.Input{
		Snapshot:    snapshot,
		Usage:       manager.usage.View(),
		PodStart:    manager.podStart,
		KeepImages:  manager.config.KeepImages,
		KeepVolumes: manager.config.KeepVolumes,
	}
}

func first(candidates []policy.Candidate, skipped map[policy.Key]bool) (policy.Candidate, bool) {
	for _, candidate := range candidates {
		if !skipped[candidate.Key()] {
			return candidate, true
		}
	}
	return policy.Candidate{}, false
}

// evict removes the candidate and reports it. Whatever it tries is skipped for the rest
// of the pass, so an object Docker reports removed but keeps listing cannot
// make the pass spin. The one exception is a build-cache batch whose prune
// deleted records. The returned error means free space could not be read; it
// is already logged.
func (manager *Manager) evict(ctx context.Context, candidate policy.Candidate, reason report.Reason, skipped map[policy.Key]bool) error {
	before, err := manager.diskStat()
	if err != nil {
		return err
	}
	eviction := report.Eviction{
		Kind:       string(candidate.Kind),
		ID:         evictionID(candidate),
		Tags:       candidate.Tags,
		LastUsed:   candidate.LastUsed,
		Reason:     reason,
		FreeBefore: before.FreeBytes,
		FreeAfter:  before.FreeBytes,
	}
	skipped[candidate.Key()] = true
	if manager.config.IsDryRun {
		eviction.IsDryRun = true
		manager.reporter.Evicted(eviction)
		return nil
	}
	if err := manager.remove(ctx, candidate); err != nil {
		if errors.Is(err, errNothingPruned) {
			manager.logger.Info("build-cache prune deleted nothing; skipping the batch for this pass", "id", eviction.ID)
		} else {
			manager.logger.Warn("eviction failed; skipping it for this pass", "kind", eviction.Kind, "id", eviction.ID, "error", err)
		}
		return nil
	}
	if candidate.Kind == policy.BuildCache {
		// A bounded prune can leave free space just short of the target, and
		// the next prune of the same batch must come before newer items. Each
		// such prune deletes a record, so the pass cannot spin on it.
		delete(skipped, candidate.Key())
	}
	if after, err := manager.diskStat(); err == nil {
		eviction.FreeAfter = after.FreeBytes
	}
	eviction.FreedBytes = eviction.FreeAfter - eviction.FreeBefore
	manager.reporter.Evicted(eviction)
	totals := manager.totals[reason.Tier()]
	totals.Count++
	totals.FreedBytes += eviction.FreedBytes
	manager.totals[reason.Tier()] = totals
	switch candidate.Kind {
	case policy.Image:
		manager.usage.DropImage(candidate.ID)
	case policy.Volume:
		manager.usage.DropVolume(candidate.ID)
	}
	return nil
}

func (manager *Manager) remove(ctx context.Context, candidate policy.Candidate) error {
	switch candidate.Kind {
	case policy.Image:
		return manager.docker.RemoveImage(ctx, candidate.ID)
	case policy.Volume:
		return manager.docker.RemoveVolume(ctx, candidate.ID)
	case policy.Container:
		return manager.removeContainer(ctx, candidate.ID, candidate.Volumes, candidate.IsForced)
	case policy.BuildCache:
		if candidate.Until.IsZero() {
			return errors.New("build-cache candidate has no until bound")
		}
		deleted, err := manager.docker.PruneBuildCache(ctx, docker.PruneOptions{
			Until:        candidate.Until,
			All:          candidate.IncludesShared,
			MaxUsedBytes: candidate.MaxUsedBytes,
		})
		if err != nil {
			return err
		}
		if deleted == 0 {
			return errNothingPruned
		}
		return nil
	}
	return fmt.Errorf("unknown candidate kind %q", candidate.Kind)
}

func (manager *Manager) removeContainer(ctx context.Context, id string, volumes []string, isForced bool) error {
	return manager.docker.RemoveContainer(ctx, id, docker.RemoveContainerOptions{
		Force: isForced,
		// Pinned volumes are never evicted, so a container mounting one keeps
		// all its volumes; its unpinned anonymous ones become candidates later.
		RemoveVolumes: !manager.config.KeepVolumes.Match(volumes...),
	})
}

func evictionID(candidate policy.Candidate) string {
	if candidate.Kind == policy.BuildCache {
		return "until " + candidate.Until.UTC().Format(time.RFC3339Nano)
	}
	return candidate.ID
}
