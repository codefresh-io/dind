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
func (m *Manager) Shutdown(ctx context.Context) {
	m.saveState()
	var sum report.EndSummary
	for _, step := range []func(context.Context){
		func(ctx context.Context) { sum.ContainersRemoved = m.removeAllContainers(ctx) },
		func(ctx context.Context) { sum.ExportImagesRemoved = m.removeExportImages(ctx) },
		m.pruneNetworks,
	} {
		if ctx.Err() != nil {
			m.d.Logger.Warn("shutdown deadline reached; skipping the remaining steps", "error", ctx.Err())
			break
		}
		step(ctx)
	}
	stat, err := m.d.Disk()
	if err != nil {
		m.d.Logger.Error("cannot read free space", "error", err)
	}
	sum.Tiers = maps.Clone(m.totals)
	sum.FreeBytes = stat.FreeBytes
	m.d.Reporter.Finished(sum)
}

// removeAllContainers lists only containers: shutdown has a hard deadline,
// and the full snapshot would put the image, volume and build-cache listings
// before the first removal.
func (m *Manager) removeAllContainers(ctx context.Context) (removed int) {
	containers, err := m.d.Docker.Containers(ctx)
	if err != nil {
		m.d.Logger.Error("cannot list containers", "error", err)
		return 0
	}
	for _, c := range containers {
		if ctx.Err() != nil {
			return removed
		}
		if m.o.Config.DryRun {
			m.d.Logger.Info("would remove container", "id", c.ID)
			continue
		}
		if err := m.removeContainer(ctx, c.ID, c.Volumes, true); err != nil {
			m.d.Logger.Warn("cannot remove container", "id", c.ID, "error", err)
			continue
		}
		removed++
	}
	return removed
}

func (m *Manager) removeExportImages(ctx context.Context) (removed int) {
	images, err := m.d.Docker.ImagesByLabel(ctx, exportImagesLabel)
	if err != nil {
		m.d.Logger.Error("cannot list images", "label", exportImagesLabel, "error", err)
		return 0
	}
	for _, img := range images {
		if ctx.Err() != nil {
			return removed
		}
		if m.o.Config.KeepImages.Match(slices.Concat(img.Tags, img.Digests)...) {
			continue
		}
		if m.o.Config.DryRun {
			m.d.Logger.Info("would remove image", "id", img.ID, "label", exportImagesLabel)
			continue
		}
		if err := m.d.Docker.RemoveImage(ctx, img.ID); err != nil {
			m.d.Logger.Warn("cannot remove image", "id", img.ID, "error", err)
			continue
		}
		removed++
	}
	return removed
}

func (m *Manager) pruneNetworks(ctx context.Context) {
	if m.o.Config.DryRun {
		m.d.Logger.Info("would prune unused networks")
		return
	}
	if err := m.d.Docker.PruneNetworks(ctx); err != nil {
		m.d.Logger.Warn("cannot prune networks", "error", err)
	}
}
