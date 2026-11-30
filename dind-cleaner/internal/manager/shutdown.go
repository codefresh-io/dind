package manager

import (
	"context"
	"maps"
	"slices"

	"github.com/codefresh-io/dind-cleaner/internal/report"
)

const exportImagesLabel = "io.codefresh.operationName=Exporting volume data"

// Shutdown writes the state file, removes what the pod's builds left running
// or temporary, and reports the end summary. ctx carries the deadline: once
// it is done the remaining Docker steps are skipped.
func (manager *Manager) Shutdown(ctx context.Context) {
	manager.saveState()
	var summary report.EndSummary
	for _, step := range []func(context.Context){
		func(ctx context.Context) { summary.ContainersRemoved = manager.removeAllContainers(ctx) },
		func(ctx context.Context) { summary.ExportImagesRemoved = manager.removeExportImages(ctx) },
		manager.pruneNetworks,
	} {
		if ctx.Err() != nil {
			manager.logger.Warn("shutdown deadline reached; skipping the remaining steps", "error", ctx.Err())
			break
		}
		step(ctx)
	}
	stat, _ := manager.diskStat()
	summary.Tiers = maps.Clone(manager.totals)
	summary.FreeBytes = stat.FreeBytes
	manager.reporter.Finished(summary)
}

// removeAllContainers lists only containers: shutdown has a hard deadline,
// and the full snapshot would put the image, volume and build-cache listings
// before the first removal.
func (manager *Manager) removeAllContainers(ctx context.Context) int {
	containers, err := manager.docker.Containers(ctx)
	if err != nil {
		manager.logger.Error("cannot list containers", "error", err)
		return 0
	}
	removed := 0
	for _, container := range containers {
		if ctx.Err() != nil {
			return removed
		}
		if manager.config.IsDryRun {
			manager.logger.Info("would remove container", "id", container.ID)
			continue
		}
		if err := manager.removeContainer(ctx, container.ID, container.Volumes, true); err != nil {
			manager.logger.Warn("cannot remove container", "id", container.ID, "error", err)
			continue
		}
		removed++
	}
	return removed
}

func (manager *Manager) removeExportImages(ctx context.Context) int {
	images, err := manager.docker.ImagesByLabel(ctx, exportImagesLabel)
	if err != nil {
		manager.logger.Error("cannot list images", "label", exportImagesLabel, "error", err)
		return 0
	}
	removed := 0
	for _, image := range images {
		if ctx.Err() != nil {
			return removed
		}
		if manager.config.KeepImages.Match(slices.Concat(image.Tags, image.Digests)...) {
			continue
		}
		if manager.config.IsDryRun {
			manager.logger.Info("would remove image", "id", image.ID, "label", exportImagesLabel)
			continue
		}
		if err := manager.docker.RemoveImage(ctx, image.ID); err != nil {
			manager.logger.Warn("cannot remove image", "id", image.ID, "error", err)
			continue
		}
		removed++
	}
	return removed
}

func (manager *Manager) pruneNetworks(ctx context.Context) {
	if manager.config.IsDryRun {
		manager.logger.Info("would prune unused networks")
		return
	}
	if err := manager.docker.PruneNetworks(ctx); err != nil {
		manager.logger.Warn("cannot prune networks", "error", err)
	}
}
