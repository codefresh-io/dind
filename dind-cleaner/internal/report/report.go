package report

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
	"github.com/codefresh-io/dind-cleaner/internal/policy"
)

type Reason string

const (
	BelowMinFree Reason = "below-min-free"
	Emergency    Reason = "emergency"
	AgeLimit     Reason = "age-limit"
	Leftover     Reason = "leftover"
)

// Tier is the stage of eviction, in the order of the harm it can do. The
// logs show it as a number.
type Tier int

const (
	TierStartup Tier = iota
	TierNormal
	TierEmergency
)

var tiers = []Tier{TierStartup, TierNormal, TierEmergency}

func (tier Tier) String() string {
	return strconv.Itoa(int(tier))
}

func (reason Reason) Tier() Tier {
	switch reason {
	case Leftover:
		return TierStartup
	case Emergency:
		return TierEmergency
	}
	return TierNormal
}

type StartSummary struct {
	Disk              disk.Stat
	Thresholds        config.DiskThresholds
	Images            int
	Volumes           int
	BuildCacheRecords int
	BuildCacheBytes   int64
	HasState          bool
	StateAge          time.Duration
}

type Eviction struct {
	Kind       string
	ID         string
	Tags       []string
	LastUsed   time.Time
	Reason     Reason
	FreedBytes int64
	FreeBefore int64
	FreeAfter  int64
	IsDryRun   bool
}

type NothingLeft struct {
	Disk   disk.Stat
	Counts policy.Counts
}

type Totals struct {
	Count      int
	FreedBytes int64
}

type EndSummary struct {
	Tiers               map[Tier]Totals
	ContainersRemoved   int
	ExportImagesRemoved int
	FreeBytes           int64
}

type Reporter interface {
	Started(StartSummary)
	Evicted(Eviction)
	NothingLeft(NothingLeft)
	Finished(EndSummary)
}

type logReporter struct {
	logger *slog.Logger
}

func NewLog(logger *slog.Logger) Reporter {
	return &logReporter{logger: logger}
}

func (reporter *logReporter) Started(summary StartSummary) {
	reporter.logger.LogAttrs(context.Background(), slog.LevelInfo, "cleaner started",
		slog.Int64("free_bytes", summary.Disk.FreeBytes),
		slog.Int64("total_bytes", summary.Disk.TotalBytes),
		slog.Int64("free_inodes", summary.Disk.FreeInodes),
		slog.Int64("total_inodes", summary.Disk.TotalInodes),
		slog.Int64("min_free_bytes", summary.Thresholds.Space.Min),
		slog.Int64("target_free_bytes", summary.Thresholds.Space.Target),
		slog.Int64("emergency_free_bytes", summary.Thresholds.Space.Emergency),
		slog.Int64("min_free_inodes", summary.Thresholds.Inodes.Min),
		slog.Int64("target_free_inodes", summary.Thresholds.Inodes.Target),
		slog.Int64("emergency_free_inodes", summary.Thresholds.Inodes.Emergency),
		slog.Int("images", summary.Images),
		slog.Int("volumes", summary.Volumes),
		slog.Int("build_cache_records", summary.BuildCacheRecords),
		slog.Int64("build_cache_bytes", summary.BuildCacheBytes),
		slog.Bool("state_found", summary.HasState),
		slog.Int64("state_age_seconds", int64(summary.StateAge/time.Second)),
	)
}

func (reporter *logReporter) Evicted(eviction Eviction) {
	message := "evicted"
	if eviction.IsDryRun {
		message = "would evict"
	}
	attrs := []slog.Attr{slog.String("kind", eviction.Kind), slog.String("id", eviction.ID)}
	if len(eviction.Tags) > 0 {
		attrs = append(attrs, slog.String("tags", strings.Join(eviction.Tags, ",")))
	}
	attrs = append(attrs,
		slog.String("last_used", eviction.LastUsed.UTC().Format(time.RFC3339Nano)),
		slog.Int("tier", int(eviction.Reason.Tier())),
		slog.String("reason", string(eviction.Reason)),
		slog.Int64("freed_bytes_approx", eviction.FreedBytes),
		slog.Int64("free_before_bytes", eviction.FreeBefore),
		slog.Int64("free_after_bytes", eviction.FreeAfter),
	)
	reporter.logger.LogAttrs(context.Background(), slog.LevelInfo, message, attrs...)
}

func (reporter *logReporter) NothingLeft(nothingLeft NothingLeft) {
	reporter.logger.LogAttrs(context.Background(), slog.LevelInfo, "nothing left to evict",
		slog.Int64("free_bytes", nothingLeft.Disk.FreeBytes),
		slog.Int("images_in_use", nothingLeft.Counts.ImagesInUse),
		slog.Int("volumes_in_use", nothingLeft.Counts.VolumesInUse),
		slog.Int("build_cache_in_use", nothingLeft.Counts.BuildCacheInUse),
		slog.Int("containers", nothingLeft.Counts.Containers),
		slog.Int("pinned", nothingLeft.Counts.Pinned),
		slog.Int("this_build", nothingLeft.Counts.ThisBuild),
	)
}

func (reporter *logReporter) Finished(summary EndSummary) {
	attrs := make([]slog.Attr, 0, 9)
	for _, tier := range tiers {
		totals := summary.Tiers[tier]
		prefix := "tier" + tier.String()
		attrs = append(attrs,
			slog.Int(prefix+"_evictions", totals.Count),
			slog.Int64(prefix+"_freed_bytes_approx", totals.FreedBytes),
		)
	}
	attrs = append(attrs,
		slog.Int("shutdown_containers_removed", summary.ContainersRemoved),
		slog.Int("shutdown_export_images_removed", summary.ExportImagesRemoved),
		slog.Int64("free_bytes", summary.FreeBytes),
	)
	reporter.logger.LogAttrs(context.Background(), slog.LevelInfo, "cleaner finished", attrs...)
}
