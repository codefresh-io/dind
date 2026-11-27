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
	for _, step := range []func(context.Context){m.removeAllContainers, m.removeExportImages, m.pruneNetworks} {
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
	m.d.Reporter.Finished(report.EndSummary{Tiers: maps.Clone(m.totals), FreeBytes: stat.FreeBytes})
}

// removeAllContainers lists only containers: shutdown has a hard deadline,
// and the full snapshot would put the image, volume and build-cache listings
// before the first removal.
func (m *Manager) removeAllContainers(ctx context.Context) {
	containers, err := m.d.Docker.Containers(ctx)
	if err != nil {
		m.d.Logger.Error("cannot list containers", "error", err)
		return
	}
	for _, c := range containers {
		if ctx.Err() != nil {
			return
		}
		if m.o.Config.DryRun {
			m.d.Logger.Info("would remove container", "id", c.ID)
			continue
		}
		if err := m.removeContainer(ctx, c.ID, c.Volumes, true); err != nil {
			m.d.Logger.Warn("cannot remove container", "id", c.ID, "error", err)
		}
	}
}

func (m *Manager) removeExportImages(ctx context.Context) {
	images, err := m.d.Docker.ImagesByLabel(ctx, exportImagesLabel)
	if err != nil {
		m.d.Logger.Error("cannot list images", "label", exportImagesLabel, "error", err)
		return
	}
	for _, img := range images {
		if ctx.Err() != nil {
			return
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
		}
	}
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
